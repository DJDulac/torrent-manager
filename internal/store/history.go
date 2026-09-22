package store

import (
	"context"
	"fmt"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
)

// sampleBucket is the history resolution. Five minutes is fine enough to
// give a 72-hour seeding window a believable slope, which is what the risk
// projection needs.
const sampleBucket = 5 * 60

// WriteSamples records a history point per torrent, at bucket resolution.
// Re-writing the same bucket replaces it, so a poll every 3s costs one row
// per torrent per five minutes rather than one per poll.
func (s *Store) WriteSamples(ctx context.Context, instanceID int64, list []model.Torrent) error {
	if len(list) == 0 {
		return nil
	}
	bucket := (now() / sampleBucket) * sampleBucket

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO torrent_samples (instance_id, infohash, bucket, uploaded, downloaded, ratio, up_speed)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(instance_id, infohash, bucket) DO UPDATE SET
			uploaded=excluded.uploaded, downloaded=excluded.downloaded,
			ratio=excluded.ratio, up_speed=excluded.up_speed`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, t := range list {
		if _, err := stmt.ExecContext(ctx, instanceID, t.Hash, bucket,
			t.Uploaded, t.Downloaded, t.Ratio, t.UpSpeed); err != nil {
			return fmt.Errorf("writing sample: %w", err)
		}
	}
	return tx.Commit()
}

// Samples returns a torrent's history within a window.
func (s *Store) Samples(ctx context.Context, ref model.TorrentRef, since int64) ([]model.Sample, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT bucket, uploaded, downloaded, ratio, up_speed FROM torrent_samples
		WHERE instance_id = ? AND infohash = ? AND bucket >= ?
		ORDER BY bucket`, ref.Instance, ref.Hash, since)
	if err != nil {
		return nil, fmt.Errorf("reading samples: %w", err)
	}
	defer rows.Close()

	var out []model.Sample
	for rows.Next() {
		var sm model.Sample
		if err := rows.Scan(&sm.Bucket, &sm.Uploaded, &sm.Downloaded, &sm.Ratio, &sm.UpSpeed); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

// RecentUploadRate estimates bytes/second of upload for a torrent from its
// samples, which is what the risk projection extrapolates from. It returns
// 0 when there is not enough history to say anything.
func (s *Store) RecentUploadRate(ctx context.Context, ref model.TorrentRef, window time.Duration) (float64, error) {
	since := now() - int64(window.Seconds())
	var (
		first, last   int64
		firstT, lastT int64
		n             int
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MIN(bucket),0), COALESCE(MAX(bucket),0)
		FROM torrent_samples WHERE instance_id = ? AND infohash = ? AND bucket >= ?`,
		ref.Instance, ref.Hash, since).Scan(&n, &firstT, &lastT)
	if err != nil || n < 2 || lastT <= firstT {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT uploaded FROM torrent_samples WHERE instance_id=? AND infohash=? AND bucket=?`,
		ref.Instance, ref.Hash, firstT).Scan(&first); err != nil {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT uploaded FROM torrent_samples WHERE instance_id=? AND infohash=? AND bucket=?`,
		ref.Instance, ref.Hash, lastT).Scan(&last); err != nil {
		return 0, err
	}
	if last < first {
		return 0, nil // counters reset, e.g. after a recheck
	}
	return float64(last-first) / float64(lastT-firstT), nil
}

// WriteRollups folds current totals into the hourly rollup tables, per
// instance and per tracker.
func (s *Store) WriteRollups(ctx context.Context) error {
	hour := (now() / 3600) * 3600
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, spec := range []struct{ scope, col string }{
		{"instance", "instance_id"},
		{"tracker", "tracker_id"},
	} {
		q := fmt.Sprintf(`
			INSERT INTO rollup_hourly (scope, scope_id, hour, torrents, size, uploaded, downloaded)
			SELECT '%s', %s, ?, COUNT(*), COALESCE(SUM(size),0),
			       COALESCE(SUM(uploaded),0), COALESCE(SUM(downloaded),0)
			FROM torrents WHERE %s IS NOT NULL GROUP BY %s
			ON CONFLICT(scope, scope_id, hour) DO UPDATE SET
				torrents=excluded.torrents, size=excluded.size,
				uploaded=excluded.uploaded, downloaded=excluded.downloaded`,
			spec.scope, spec.col, spec.col, spec.col)
		if _, err := tx.ExecContext(ctx, q, hour); err != nil {
			return fmt.Errorf("writing %s rollup: %w", spec.scope, err)
		}
	}
	return tx.Commit()
}

// RollupPoint is one hourly aggregate.
type RollupPoint struct {
	Hour       int64 `json:"t"`
	ScopeID    int64 `json:"scope_id"`
	Torrents   int64 `json:"torrents"`
	Size       int64 `json:"size"`
	Uploaded   int64 `json:"uploaded"`
	Downloaded int64 `json:"downloaded"`
}

// Rollups reads a scope's history.
func (s *Store) Rollups(ctx context.Context, scope string, since int64) ([]RollupPoint, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT hour, scope_id, torrents, size, uploaded, downloaded FROM rollup_hourly
		WHERE scope = ? AND hour >= ? ORDER BY hour`, scope, since)
	if err != nil {
		return nil, fmt.Errorf("reading rollups: %w", err)
	}
	defer rows.Close()
	var out []RollupPoint
	for rows.Next() {
		var p RollupPoint
		if err := rows.Scan(&p.Hour, &p.ScopeID, &p.Torrents, &p.Size, &p.Uploaded, &p.Downloaded); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Stats is the dashboard summary.
type Stats struct {
	Torrents     int64            `json:"torrents"`
	SizeBytes    int64            `json:"size_bytes"`
	Uploaded     int64            `json:"uploaded"`
	Downloaded   int64            `json:"downloaded"`
	UpSpeed      int64            `json:"up_speed"`
	DlSpeed      int64            `json:"dl_speed"`
	ByGroup      map[string]int64 `json:"by_group"`
	ByRisk       map[string]int64 `json:"by_risk"`
	Unregistered int64            `json:"unregistered"`
	Stale        int64            `json:"stale"`
	CrossSeeded  int64            `json:"cross_seeded"`
	Instances    int64            `json:"instances"`
	InstancesUp  int64            `json:"instances_up"`
	Trackers     int64            `json:"trackers"`
	Revision     int64            `json:"revision"`
}

// Stats computes the dashboard numbers in one pass per dimension.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{ByGroup: map[string]int64{}, ByRisk: map[string]int64{}, Revision: s.Revision()}

	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(size),0), COALESCE(SUM(uploaded),0),
		       COALESCE(SUM(downloaded),0), COALESCE(SUM(up_speed),0), COALESCE(SUM(dl_speed),0),
		       COALESCE(SUM(CASE WHEN unregistered THEN 1 ELSE 0 END),0),
		       COALESCE(SUM(CASE WHEN stale THEN 1 ELSE 0 END),0)
		FROM torrents`).Scan(&st.Torrents, &st.SizeBytes, &st.Uploaded, &st.Downloaded,
		&st.UpSpeed, &st.DlSpeed, &st.Unregistered, &st.Stale)
	if err != nil {
		return st, fmt.Errorf("computing stats: %w", err)
	}

	for _, spec := range []struct {
		col string
		dst map[string]int64
	}{
		{"state_group", st.ByGroup},
		{"risk", st.ByRisk},
	} {
		rows, err := s.db.QueryContext(ctx,
			`SELECT `+spec.col+`, COUNT(*) FROM torrents GROUP BY `+spec.col)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var k string
			var n int64
			if err := rows.Scan(&k, &n); err != nil {
				rows.Close()
				return st, err
			}
			spec.dst[k] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return st, err
		}
	}

	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (SELECT infohash FROM torrents GROUP BY infohash HAVING COUNT(*) > 1)`).
		Scan(&st.CrossSeeded); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN state = 'ok' THEN 1 ELSE 0 END),0) FROM instances`).
		Scan(&st.Instances, &st.InstancesUp); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trackers`).Scan(&st.Trackers); err != nil {
		return st, err
	}
	return st, nil
}

// Prune applies the retention windows and reclaims space. It returns the
// number of rows removed per table, for metrics and the log line.
func (s *Store) Prune(ctx context.Context, retainSamples, retainRollups, retainAudit time.Duration) (map[string]int64, error) {
	out := map[string]int64{}
	specs := []struct {
		table, col string
		cutoff     int64
	}{
		{"torrent_samples", "bucket", now() - int64(retainSamples.Seconds())},
		{"rollup_hourly", "hour", now() - int64(retainRollups.Seconds())},
		{"audit_log", "at", now() - int64(retainAudit.Seconds())},
		{"sessions", "expires_at", now()},
	}
	for _, sp := range specs {
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM `+sp.table+` WHERE `+sp.col+` < ?`, sp.cutoff)
		if err != nil {
			return out, fmt.Errorf("pruning %s: %w", sp.table, err)
		}
		n, _ := res.RowsAffected()
		out[sp.table] = n
	}
	// Content identities whose torrent is no longer mirrored anywhere.
	// There is no foreign key on purpose — the identity is a property of
	// the infohash and outlives any one instance holding it — so this is
	// where the orphans go.
	if n, err := s.PruneOrphanContent(ctx); err != nil {
		return out, err
	} else {
		out["torrent_content"] = n
	}

	if n, err := s.PruneOrphanDrafts(ctx); err != nil {
		return out, err
	} else {
		out["content_drafts"] = n
	}

	// Samples whose torrent is long gone: keep them only while the audit
	// window can still explain what happened to it.
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM torrent_samples WHERE NOT EXISTS (
			SELECT 1 FROM torrents t
			WHERE t.instance_id = torrent_samples.instance_id
			  AND t.infohash = torrent_samples.infohash)
		  AND bucket < ?`, now()-int64(retainAudit.Seconds()))
	if err != nil {
		return out, fmt.Errorf("pruning orphaned samples: %w", err)
	}
	n, _ := res.RowsAffected()
	out["torrent_samples"] += n

	for _, p := range []string{"PRAGMA incremental_vacuum", "PRAGMA optimize"} {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return out, fmt.Errorf("%s: %w", p, err)
		}
	}
	return out, nil
}

// HourlyTotals aggregates a scope's rollups across every id, for the
// instance-wide series the dashboard plots.
//
// The `uploaded` figure is cumulative, because that is what the instances
// report. Callers that want "uploaded during this hour" difference
// consecutive points and clamp negatives: a recheck, a removal or a
// statistics reset makes the counter go down, and reading that as a
// wraparound would invent an enormous spike.
func (s *Store) HourlyTotals(ctx context.Context, scope string, since int64) ([]RollupPoint, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT hour, 0, SUM(torrents), SUM(size), SUM(uploaded), SUM(downloaded)
		FROM rollup_hourly WHERE scope = ? AND hour >= ?
		GROUP BY hour ORDER BY hour`, scope, since)
	if err != nil {
		return nil, fmt.Errorf("reading hourly totals: %w", err)
	}
	defer rows.Close()

	var out []RollupPoint
	for rows.Next() {
		var p RollupPoint
		if err := rows.Scan(&p.Hour, &p.ScopeID, &p.Torrents, &p.Size, &p.Uploaded, &p.Downloaded); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// WriteRollupAt writes one hourly rollup point directly. WriteRollups
// folds the *current* totals, which is all the maintenance loop needs;
// this exists for backfill — importing history, or `tm demo seed` giving
// the dashboard's charts something to draw.
func (s *Store) WriteRollupAt(ctx context.Context, scope string, scopeID, hour int64, p RollupPoint) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO rollup_hourly (scope, scope_id, hour, torrents, size, uploaded, downloaded)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(scope, scope_id, hour) DO UPDATE SET
			torrents=excluded.torrents, size=excluded.size,
			uploaded=excluded.uploaded, downloaded=excluded.downloaded`,
		scope, scopeID, hour, p.Torrents, p.Size, p.Uploaded, p.Downloaded)
	if err != nil {
		return fmt.Errorf("writing rollup point: %w", err)
	}
	return nil
}
