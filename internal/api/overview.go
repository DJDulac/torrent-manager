package api

import (
	"errors"
	"net/http"
	"runtime"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

// overviewApp is what the dashboard says about the process itself.
type overviewApp struct {
	Version         string `json:"version"`
	Commit          string `json:"commit"`
	GoVersion       string `json:"go_version"`
	StartedAt       int64  `json:"started_at"`
	UptimeSeconds   int64  `json:"uptime_seconds"`
	SchemaVersion   int    `json:"schema_version"`
	SchemaAvailable int    `json:"schema_available"`
	DBSizeBytes     int64  `json:"db_size_bytes"`
	Revision        int64  `json:"revision"`
	Sessions        int64  `json:"sessions"`
	SSEClients      int    `json:"sse_clients"`
}

// overviewPoll describes polling health without repeating the instance list.
type overviewPoll struct {
	IntervalSeconds       int64 `json:"interval_seconds"`
	TrackerRefreshSeconds int64 `json:"tracker_refresh_seconds"`
	InstancesConfigured   int   `json:"instances_configured"`
	InstancesEnabled      int   `json:"instances_enabled"`
	InstancesOK           int   `json:"instances_ok"`
	// StalestSuccessAge is how long ago the least recently polled enabled
	// instance last succeeded. It is the one number that says "polling has
	// quietly stopped" without reading a table.
	StalestSuccessAge int64 `json:"stalest_success_age_seconds"`
}

type overviewProwlarr struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Indexers   int    `json:"indexers"`
	LastSyncAt int64  `json:"last_sync_at"`
	LastError  string `json:"last_error,omitempty"`
}

type overviewRetention struct {
	SamplesHours int64 `json:"samples_hours"`
	RollupsHours int64 `json:"rollups_hours"`
	AuditHours   int64 `json:"audit_hours"`
	Hour         int   `json:"maintenance_hour"`
}

type overviewResponse struct {
	App       overviewApp        `json:"app"`
	Totals    store.Stats        `json:"totals"`
	Poll      overviewPoll       `json:"poll"`
	Prowlarr  overviewProwlarr   `json:"prowlarr"`
	Retention overviewRetention  `json:"retention"`
	Activity  store.AuditSummary `json:"activity"`
	// Series is cumulative per hour, instance-wide. The client differences
	// consecutive points to get per-hour throughput; see store.HourlyTotals.
	Series []store.RollupPoint `json:"series"`
	Range  string              `json:"range"`
}

// handleOverview answers the dashboard in one request: process facts,
// totals, polling health, and the throughput series for the selected
// range. The instance and tracker lists are deliberately not repeated
// here — the UI already holds them for its filter controls.
func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now()

	rangeParam := r.URL.Query().Get("range")
	if rangeParam == "" {
		rangeParam = "24h"
	}
	since, err := rangeSince(rangeParam, now.Unix())
	if err != nil {
		s.failErr(w, r, err)
		return
	}

	totals, err := s.Store.Stats(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	applied, available, _, err := s.Store.SchemaStatus(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	dbSize, err := s.Store.Size(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	sessions, err := s.Store.CountSessions(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	instances, err := s.Store.ListInstances(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	trackers, err := s.Store.ListTrackers(ctx)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	activity, err := s.Store.AuditSummary(ctx, since)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	series, err := s.Store.HourlyTotals(ctx, "instance", since)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if series == nil {
		series = []store.RollupPoint{}
	}

	out := overviewResponse{
		App: overviewApp{
			Version:         s.Version,
			Commit:          s.Commit,
			GoVersion:       runtime.Version(),
			StartedAt:       s.Started.Unix(),
			UptimeSeconds:   int64(now.Sub(s.Started).Seconds()),
			SchemaVersion:   applied,
			SchemaAvailable: available,
			DBSizeBytes:     dbSize,
			Revision:        s.Store.Revision(),
			Sessions:        sessions,
			SSEClients:      s.Hub.Clients(),
		},
		Totals: totals,
		Poll: overviewPoll{
			IntervalSeconds:       int64(s.Config.Poll.Interval.Seconds()),
			TrackerRefreshSeconds: int64(s.Config.Poll.TrackerRefresh.Seconds()),
			InstancesConfigured:   len(instances),
		},
		Retention: overviewRetention{
			SamplesHours: int64(s.Config.Database.RetainSamples.Hours()),
			RollupsHours: int64(s.Config.Database.RetainRollups.Hours()),
			AuditHours:   int64(s.Config.Database.RetainAudit.Hours()),
			Hour:         s.Config.Database.MaintenanceHour,
		},
		Activity: activity,
		Series:   series,
		Range:    rangeParam,
	}

	for _, in := range instances {
		if !in.Enabled {
			continue
		}
		out.Poll.InstancesEnabled++
		if in.State == model.InstanceOK {
			out.Poll.InstancesOK++
		}
		if in.LastOKAt == 0 {
			// Never polled at all is the stalest possible answer.
			out.Poll.StalestSuccessAge = -1
			continue
		}
		if age := now.Unix() - in.LastOKAt; out.Poll.StalestSuccessAge >= 0 && age > out.Poll.StalestSuccessAge {
			out.Poll.StalestSuccessAge = age
		}
	}

	for _, k := range trackers {
		if k.ProwlarrSynced {
			out.Prowlarr.Indexers++
		}
	}
	cfg, err := s.Store.GetProwlarr(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		s.failErr(w, r, err)
		return
	default:
		out.Prowlarr.Configured = true
		out.Prowlarr.Enabled = cfg.Enabled
		out.Prowlarr.LastSyncAt = cfg.LastSyncAt
		out.Prowlarr.LastError = cfg.LastError
	}

	s.ok(w, r, http.StatusOK, out)
}

// handleTrackerUsage reports how a tracker's torrents are organised on the
// instances: qBittorrent categories, and the tags in use within each.
func (s *Server) handleTrackerUsage(w http.ResponseWriter, r *http.Request) {
	k, err := s.Store.GetTracker(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	usage, err := s.Store.TrackerUsage(r.Context(), k.ID)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if usage == nil {
		usage = []store.CategoryUsage{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": usage})
}
