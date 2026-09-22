package content

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

// Algo is the key algorithm version. Bumping it makes every stored row
// look unscanned, so a change in how keys are computed triggers a
// re-sweep instead of silently mixing old and new keys in one group.
const Algo = 1

// Scanner computes content identity in the background.
//
// The work is one torrents/export per infohash, which is why it is bounded
// and pausable rather than eager: on a large pool it is hours of traffic,
// and none of it is urgent. It is shaped like poller.RiskRunner — a Run
// loop plus a Trigger — but lives here because the unit of work is an
// infohash, not an instance, so gating it on one instance's poll cycle
// would serialise it behind that instance's backoff.
type Scanner struct {
	store   *store.Store
	hub     *sse.Hub
	clients *qbit.Pool
	cfg     config.Content
	timeout time.Duration
	log     zerolog.Logger
	notify  chan struct{}
}

// NewScanner returns a scanner. Nothing runs until Run is called.
func NewScanner(st *store.Store, hub *sse.Hub, clients *qbit.Pool, cfg config.Content, timeout time.Duration, log zerolog.Logger) *Scanner {
	return &Scanner{
		store:   st,
		hub:     hub,
		clients: clients,
		cfg:     cfg,
		timeout: timeout,
		log:     log.With().Str("component", "content").Logger(),
		notify:  make(chan struct{}, 1),
	}
}

// Trigger asks for a batch now rather than at the next tick — after a
// resume, or when a poll has just added torrents.
func (s *Scanner) Trigger() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Run sweeps until the context is cancelled.
func (s *Scanner) Run(ctx context.Context) {
	if !s.cfg.Enabled {
		s.log.Info().Msg("content scan disabled")
		return
	}

	// A short delay so the first poll has populated something to scan.
	wait := 20 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.notify:
		case <-time.After(wait):
		}

		done, err := s.Batch(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			s.log.Error().Err(err).Msg("content scan batch failed")
			wait = s.cfg.IdleInterval
		case done == 0:
			// Nothing to do: the sweep has caught up.
			wait = s.cfg.IdleInterval
		default:
			wait = s.cfg.Interval
		}
	}
}

// Batch scans up to one batch of torrents and reports how many it looked
// at. The CLI calls this too, so there is one implementation of the work.
func (s *Scanner) Batch(ctx context.Context) (int, error) {
	state, err := s.store.ScanState(ctx)
	if err != nil {
		return 0, err
	}
	// Pause is read from the database every batch, because `tm content
	// pause` runs in a different process from `tm serve` and the two share
	// only this file.
	if state.Paused {
		s.publish(ctx)
		return 0, nil
	}

	candidates, cursor, err := s.store.NextScanBatch(
		ctx, state.Cursor, Algo, s.cfg.MaxAttempts, time.Now().Unix(), s.cfg.Batch)
	if err != nil {
		return 0, err
	}

	sweep, sweepStarted := state.Sweep, state.SweepStarted
	if len(candidates) < s.cfg.Batch {
		// The sweep reached the end of the key space. Start over from the
		// beginning so new torrents are picked up.
		cursor = ""
		sweep++
		sweepStarted = time.Now().Unix()
	}

	done := 0
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		if err := s.scanOne(ctx, candidate); err != nil {
			s.log.Debug().Err(err).Str("hash", short(candidate.Hash)).Msg("scan failed")
		}
		done++
	}

	if err := s.store.SaveScanProgress(ctx, cursor, sweep, sweepStarted, done); err != nil {
		return done, err
	}
	s.report(ctx)
	if done > 0 {
		s.log.Debug().Int("scanned", done).Int("sweep", sweep).Msg("content batch complete")
	}
	return done, nil
}

// scanOne exports one torrent and records what its metadata says.
func (s *Scanner) scanOne(ctx context.Context, candidate store.ScanCandidate) error {
	in, err := s.store.GetInstance(ctx, candidate.Instance)
	if err != nil {
		return err
	}
	// A down or unusable instance must not stall the sweep: the cursor has
	// already moved past this hash, and the next sweep will retry it.
	if !in.Enabled || in.Undecryptable {
		return nil
	}

	client, err := s.clients.Get(in.ID, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       s.timeout,
	})
	if err != nil {
		return s.fail(ctx, candidate.Hash, model.ContentRetry, err.Error())
	}

	exportCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	start := time.Now()
	data, err := client.Export(exportCtx, candidate.Hash)
	metrics.ContentExportDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		return s.fail(ctx, candidate.Hash, model.ContentRetry, err.Error())
	}

	meta, err := torrentfile.ParseMeta(data)
	if err != nil {
		// Bencode will not parse differently next time.
		return s.fail(ctx, candidate.Hash, model.ContentUnsupported, err.Error())
	}
	// A free guard: qBittorrent handing back the wrong file would poison a
	// group silently, and the exported metadata identifies itself.
	if meta.InfoHash != candidate.Hash {
		return s.fail(ctx, candidate.Hash, model.ContentUnsupported,
			fmt.Sprintf("export returned %s", short(meta.InfoHash)))
	}

	keys := KeysFrom(meta)
	if keys.Layout == "" {
		// No usable file list — a v2-only torrent, say. Retrying cannot
		// change that.
		return s.fail(ctx, candidate.Hash, model.ContentUnsupported, "no usable file list")
	}

	err = s.store.SaveContent(ctx, model.Content{
		InfoHash:    candidate.Hash,
		Status:      model.ContentOK,
		Algo:        Algo,
		LayoutKey:   keys.Layout,
		LooseKey:    keys.Loose,
		PieceDigest: keys.PieceDigest,
		PieceLength: keys.PieceLength,
		FileCount:   keys.FileCount,
		ContentSize: keys.ContentSize,
		Private:     meta.Private,
		BaseName:    meta.Name,
		ScannedAt:   time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	metrics.ContentScanned.WithLabelValues("ok").Inc()
	return nil
}

// fail records why a torrent could not be identified. A retry is
// rescheduled with backoff; an unsupported torrent is left alone until
// something re-arms it.
func (s *Scanner) fail(ctx context.Context, hash, status, reason string) error {
	existing, err := s.store.ContentFor(ctx, hash)
	attempts := 1
	if err == nil {
		attempts = existing.Attempts + 1
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	metrics.ContentScanned.WithLabelValues(status).Inc()
	return s.store.SaveContent(ctx, model.Content{
		InfoHash:  hash,
		Status:    status,
		Algo:      Algo,
		Attempts:  attempts,
		LastError: reason,
		ScannedAt: time.Now().Unix(),
	})
}

// report refreshes the gauges and pushes progress to the UI, once per
// batch — the same place RiskRunner updates its tracker gauges.
func (s *Scanner) report(ctx context.Context) {
	progress, err := s.store.ScanProgress(ctx)
	if err != nil {
		s.log.Debug().Err(err).Msg("reading scan progress")
		return
	}
	metrics.ContentStatus.WithLabelValues("ok").Set(float64(progress.Scanned))
	metrics.ContentStatus.WithLabelValues("retry").Set(float64(progress.Retry))
	metrics.ContentStatus.WithLabelValues("unsupported").Set(float64(progress.Unsupported))
	metrics.ContentPending.Set(float64(progress.Pending))
	metrics.ContentGroups.Set(float64(progress.Groups))
	metrics.ContentSweep.Set(float64(progress.Sweep))
	if progress.Paused {
		metrics.ContentPaused.Set(1)
	} else {
		metrics.ContentPaused.Set(0)
	}

	s.hub.Publish(sse.EventContent, 0, map[string]any{
		"scanned": progress.Scanned,
		"pending": progress.Pending,
		"groups":  progress.Groups,
		"paused":  progress.Paused,
		"sweep":   progress.Sweep,
	})
	metrics.SSEEvents.WithLabelValues(sse.EventContent).Inc()
}

// publish pushes progress without having scanned anything, so a pause is
// visible in the UI immediately.
func (s *Scanner) publish(ctx context.Context) { s.report(ctx) }

func short(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}
