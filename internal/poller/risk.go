package poller

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/policy"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

// RiskRunner recomputes tracker risk. It runs hourly as well as on demand,
// because time passing alone can change the answer: a window expires while
// nothing about the torrent moved.
type RiskRunner struct {
	store  *store.Store
	hub    *sse.Hub
	log    zerolog.Logger
	notify chan struct{}
}

// NewRiskRunner returns a runner.
func NewRiskRunner(st *store.Store, hub *sse.Hub, log zerolog.Logger) *RiskRunner {
	return &RiskRunner{
		store:  st,
		hub:    hub,
		log:    log.With().Str("component", "risk").Logger(),
		notify: make(chan struct{}, 1),
	}
}

// Trigger asks for a pass now, after a policy or attribution change.
func (r *RiskRunner) Trigger() {
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

// Run evaluates on a timer and on demand until the context is cancelled.
func (r *RiskRunner) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	// A first pass shortly after startup, once instances have had a chance
	// to report something worth evaluating.
	first := time.NewTimer(30 * time.Second)
	defer first.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			r.once(ctx)
		case <-ticker.C:
			r.once(ctx)
		case <-r.notify:
			r.once(ctx)
		}
	}
}

func (r *RiskRunner) once(ctx context.Context) {
	start := time.Now()
	candidates, policies, err := r.store.PolicyCandidates(ctx)
	if err != nil {
		r.log.Error().Err(err).Msg("loading policy candidates")
		return
	}
	if len(candidates) == 0 {
		r.updateTrackerGauges(ctx)
		return
	}

	now := time.Now()
	updates := make([]store.RiskUpdate, 0, len(candidates))
	for _, t := range candidates {
		if t.Tracker == nil {
			continue
		}
		p := policies[t.Tracker.Slug]
		if p == nil {
			continue
		}
		in := policy.Inputs{Now: now}
		// The upload-rate projection costs a query per torrent, so it is
		// only fetched for the torrents whose verdict can actually turn on
		// it: those inside the tail of an open window.
		if needsProjection(t, p, now) {
			rate, err := r.store.RecentUploadRate(ctx, t.Ref(), 6*time.Hour)
			if err != nil {
				r.log.Debug().Err(err).Str("hash", short(t.Hash)).Msg("reading upload rate")
			}
			in.UploadRate = rate
		}
		v := policy.Evaluate(t, p, in)
		updates = append(updates, store.RiskUpdate{Ref: t.Ref(), Risk: v.Risk, Reason: v.Reason})
	}

	changed, err := r.store.ApplyRisk(ctx, updates)
	if err != nil {
		r.log.Error().Err(err).Msg("applying risk")
		return
	}
	r.log.Debug().
		Int("evaluated", len(updates)).Int("changed", changed).
		Dur("duration", time.Since(start)).Msg("risk pass complete")

	if changed > 0 {
		r.hub.Publish(sse.EventTracker, r.store.Revision(), map[string]any{"risk_updated": changed})
		metrics.SSEEvents.WithLabelValues(sse.EventTracker).Inc()
	}
	r.updateTrackerGauges(ctx)
}

// needsProjection reports whether a torrent is close enough to its
// deadline that the extrapolated upload rate could change the verdict.
func needsProjection(t model.Torrent, p *model.Policy, now time.Time) bool {
	if p.HNRWindow == nil || p.MinRatio == nil || t.AddedOn == 0 {
		return false
	}
	if !model.Active(t.State) {
		return false // an inactive torrent is at risk regardless of rate
	}
	window := float64(*p.HNRWindow)
	if window <= 0 {
		return false
	}
	remaining := float64(t.AddedOn+*p.HNRWindow) - float64(now.Unix())
	return remaining > 0 && remaining/window < 0.25
}

func (r *RiskRunner) updateTrackerGauges(ctx context.Context) {
	trackers, err := r.store.ListTrackers(ctx)
	if err != nil {
		r.log.Error().Err(err).Msg("listing trackers for metrics")
		return
	}
	for _, k := range trackers {
		metrics.TorrentsByTracker.WithLabelValues(k.Slug, model.RiskAtRisk).Set(float64(k.AtRisk))
		metrics.TorrentsByTracker.WithLabelValues(k.Slug, model.RiskBreached).Set(float64(k.Breached))
		other := k.Torrents - k.AtRisk - k.Breached
		if other < 0 {
			other = 0
		}
		metrics.TorrentsByTracker.WithLabelValues(k.Slug, "ok").Set(float64(other))
	}
}

func short(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}
