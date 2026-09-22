package poller

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/store"
)

// Maintenance folds rollups hourly and prunes once a day. Both are cheap
// and boring, which is the point: retention that needs attention does not
// get run.
type Maintenance struct {
	store *store.Store
	cfg   config.Database
	log   zerolog.Logger
}

// NewMaintenance returns the maintenance loop.
func NewMaintenance(st *store.Store, cfg config.Database, log zerolog.Logger) *Maintenance {
	return &Maintenance{store: st, cfg: cfg, log: log.With().Str("component", "maintenance").Logger()}
}

// Run folds rollups every hour and prunes at the configured local hour.
func (m *Maintenance) Run(ctx context.Context) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	check := time.NewTicker(10 * time.Minute)
	defer check.Stop()

	m.rollup(ctx)
	m.reportSize(ctx)

	var lastPrune time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
			m.rollup(ctx)
			m.reportSize(ctx)
		case <-check.C:
			now := time.Now()
			if now.Hour() == m.cfg.MaintenanceHour && now.Sub(lastPrune) > 12*time.Hour {
				lastPrune = now
				m.prune(ctx)
			}
		}
	}
}

func (m *Maintenance) rollup(ctx context.Context) {
	if err := m.store.WriteRollups(ctx); err != nil {
		m.log.Error().Err(err).Msg("writing rollups")
	}
}

func (m *Maintenance) prune(ctx context.Context) {
	start := time.Now()
	pruned, err := m.store.Prune(ctx, m.cfg.RetainSamples, m.cfg.RetainRollups, m.cfg.RetainAudit)
	if err != nil {
		m.log.Error().Err(err).Msg("pruning")
		return
	}
	total := int64(0)
	for table, n := range pruned {
		metrics.MaintenancePruned.WithLabelValues(table).Add(float64(n))
		total += n
	}
	metrics.MaintenanceRun.Set(float64(time.Now().Unix()))
	m.log.Info().Int64("rows", total).Dur("duration", time.Since(start)).Msg("maintenance complete")
	m.reportSize(ctx)
}

func (m *Maintenance) reportSize(ctx context.Context) {
	size, err := m.store.Size(ctx)
	if err != nil {
		m.log.Debug().Err(err).Msg("reading database size")
		return
	}
	metrics.DBSize.Set(float64(size))
}
