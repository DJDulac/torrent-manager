package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/sblah/torrent-manager/internal/model"
)

// ListTrackers returns every tracker with its policy and aggregates.
func (s *Store) ListTrackers(ctx context.Context) ([]model.Tracker, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT k.id, k.slug, k.name, k.site_url, k.prowlarr_id, k.prowlarr_synced,
		       p.min_seed_time_s, p.min_ratio, p.hnr_window_s, p.target_ratio,
		       p.max_active, COALESCE(p.require_both,0), COALESCE(p.notes,'')
		FROM trackers k
		LEFT JOIN tracker_policies p ON p.tracker_id = k.id
		ORDER BY k.name`)
	if err != nil {
		return nil, fmt.Errorf("listing trackers: %w", err)
	}
	defer rows.Close()

	var out []model.Tracker
	for rows.Next() {
		k, err := scanTracker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachTrackerHosts(ctx, out); err != nil {
		return nil, err
	}
	return s.attachTrackerTotals(ctx, out)
}

func scanTracker(sc interface{ Scan(...any) error }) (model.Tracker, error) {
	var (
		k      model.Tracker
		mst    sql.NullInt64
		mr     sql.NullFloat64
		hnr    sql.NullInt64
		tr     sql.NullFloat64
		maxAct sql.NullInt64
		both   bool
		notes  string
	)
	if err := sc.Scan(&k.ID, &k.Slug, &k.Name, &k.SiteURL, &k.ProwlarrID, &k.ProwlarrSynced,
		&mst, &mr, &hnr, &tr, &maxAct, &both, &notes); err != nil {
		return k, fmt.Errorf("scanning tracker: %w", err)
	}
	p := &model.Policy{RequireBoth: both, Notes: notes}
	if mst.Valid {
		p.MinSeedTime = &mst.Int64
	}
	if mr.Valid {
		p.MinRatio = &mr.Float64
	}
	if hnr.Valid {
		p.HNRWindow = &hnr.Int64
	}
	if tr.Valid {
		p.TargetRatio = &tr.Float64
	}
	if maxAct.Valid {
		p.MaxActive = &maxAct.Int64
	}
	k.Policy = p
	return k, nil
}

func (s *Store) attachTrackerHosts(ctx context.Context, list []model.Tracker) error {
	if len(list) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tracker_id, host FROM tracker_hosts ORDER BY host`)
	if err != nil {
		return fmt.Errorf("listing tracker hosts: %w", err)
	}
	defer rows.Close()

	hosts := map[int64][]string{}
	for rows.Next() {
		var id int64
		var h string
		if err := rows.Scan(&id, &h); err != nil {
			return err
		}
		hosts[id] = append(hosts[id], h)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range list {
		list[i].Hosts = hosts[list[i].ID]
	}
	return nil
}

func (s *Store) attachTrackerTotals(ctx context.Context, list []model.Tracker) ([]model.Tracker, error) {
	if len(list) == 0 {
		return list, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT tracker_id, COUNT(*), COALESCE(SUM(size),0), COALESCE(SUM(uploaded),0),
		       COALESCE(SUM(CASE WHEN risk = 'at_risk'  THEN 1 ELSE 0 END),0),
		       COALESCE(SUM(CASE WHEN risk = 'breached' THEN 1 ELSE 0 END),0)
		FROM torrents WHERE tracker_id IS NOT NULL GROUP BY tracker_id`)
	if err != nil {
		return nil, fmt.Errorf("tracker totals: %w", err)
	}
	defer rows.Close()

	type agg struct{ n, size, up, atRisk, breached int64 }
	totals := map[int64]agg{}
	for rows.Next() {
		var id int64
		var a agg
		if err := rows.Scan(&id, &a.n, &a.size, &a.up, &a.atRisk, &a.breached); err != nil {
			return nil, err
		}
		totals[id] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range list {
		a := totals[list[i].ID]
		list[i].Torrents, list[i].SizeBytes, list[i].Uploaded = a.n, a.size, a.up
		list[i].AtRisk, list[i].Breached = a.atRisk, a.breached
	}
	return list, nil
}

// GetTracker looks one up by slug.
func (s *Store) GetTracker(ctx context.Context, slug string) (model.Tracker, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT k.id, k.slug, k.name, k.site_url, k.prowlarr_id, k.prowlarr_synced,
		       p.min_seed_time_s, p.min_ratio, p.hnr_window_s, p.target_ratio,
		       p.max_active, COALESCE(p.require_both,0), COALESCE(p.notes,'')
		FROM trackers k
		LEFT JOIN tracker_policies p ON p.tracker_id = k.id
		WHERE k.slug = ?`, slug)
	k, err := scanTracker(row)
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	if err != nil {
		return k, err
	}
	list := []model.Tracker{k}
	if err := s.attachTrackerHosts(ctx, list); err != nil {
		return k, err
	}
	list, err = s.attachTrackerTotals(ctx, list)
	if err != nil {
		return k, err
	}
	return list[0], nil
}

// UpsertTracker creates or updates a tracker by slug and returns its id.
// Prowlarr sync and manual creation share this path.
func (s *Store) UpsertTracker(ctx context.Context, k model.Tracker) (int64, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO trackers (slug, name, site_url, prowlarr_id, prowlarr_synced, created_at)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(slug) DO UPDATE SET name=excluded.name, site_url=excluded.site_url,
			prowlarr_id=excluded.prowlarr_id, prowlarr_synced=excluded.prowlarr_synced`,
		k.Slug, k.Name, k.SiteURL, k.ProwlarrID, k.ProwlarrSynced, now())
	if err != nil {
		return 0, fmt.Errorf("upserting tracker %s: %w", k.Slug, err)
	}
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM trackers WHERE slug = ?`, k.Slug).Scan(&id); err != nil {
		return 0, err
	}
	s.bumpRevision()
	return id, nil
}

// SetPolicy replaces a tracker's policy.
func (s *Store) SetPolicy(ctx context.Context, trackerID int64, p model.Policy) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tracker_policies (tracker_id, min_seed_time_s, min_ratio, hnr_window_s,
			target_ratio, max_active, require_both, notes)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(tracker_id) DO UPDATE SET
			min_seed_time_s=excluded.min_seed_time_s, min_ratio=excluded.min_ratio,
			hnr_window_s=excluded.hnr_window_s, target_ratio=excluded.target_ratio,
			max_active=excluded.max_active, require_both=excluded.require_both,
			notes=excluded.notes`,
		trackerID, p.MinSeedTime, p.MinRatio, p.HNRWindow, p.TargetRatio, p.MaxActive,
		p.RequireBoth, p.Notes)
	if err != nil {
		return fmt.Errorf("setting policy: %w", err)
	}
	s.bumpRevision()
	return nil
}

// AddTrackerHost binds an announce host to a tracker. A host belongs to
// exactly one tracker, so this reassigns rather than duplicating.
func (s *Store) AddTrackerHost(ctx context.Context, trackerID int64, host string) error {
	host = NormaliseHost(host)
	if host == "" {
		return errors.New("empty host")
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO tracker_hosts (host, tracker_id) VALUES (?,?)
		ON CONFLICT(host) DO UPDATE SET tracker_id=excluded.tracker_id`, host, trackerID); err != nil {
		return fmt.Errorf("adding tracker host: %w", err)
	}
	// Re-attribute torrents that already announce to this host.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE torrents SET tracker_id = ?
		WHERE (instance_id, infohash) IN (
			SELECT instance_id, infohash FROM torrent_trackers WHERE host = ?
		)`, trackerID, host); err != nil {
		return fmt.Errorf("re-attributing host %s: %w", host, err)
	}
	s.bumpRevision()
	return nil
}

// RemoveTrackerHost unbinds a host.
func (s *Store) RemoveTrackerHost(ctx context.Context, host string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tracker_hosts WHERE host = ?`, NormaliseHost(host))
	return err
}

// DeleteTracker removes a tracker. Torrents keep existing with a NULL
// attribution (ON DELETE SET NULL).
func (s *Store) DeleteTracker(ctx context.Context, slug string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM trackers WHERE slug = ?`, slug)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.bumpRevision()
	return nil
}

// ReplaceCategories swaps a tracker's taxonomy wholesale, as Prowlarr sync
// does.
func (s *Store) ReplaceCategories(ctx context.Context, trackerID int64, cats []model.Category) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM tracker_categories WHERE tracker_id = ?`, trackerID); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO tracker_categories (tracker_id, cat_id, newznab_id, name, parent_id)
		VALUES (?,?,?,?,?)
		ON CONFLICT(tracker_id, cat_id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	// An indexer's category tree may list the same id twice — a
	// subcategory reachable under two parents, or a tracker-native id that
	// collides with a normalised one. The first occurrence wins, which is
	// the shallowest and most general name.
	seen := make(map[int64]struct{}, len(cats))
	for _, c := range cats {
		if _, dup := seen[c.ID]; dup {
			continue
		}
		seen[c.ID] = struct{}{}
		if _, err := stmt.ExecContext(ctx, trackerID, c.ID, c.Newznab, c.Name, c.Parent); err != nil {
			return fmt.Errorf("inserting category %d: %w", c.ID, err)
		}
	}
	return tx.Commit()
}

// Categories returns a tracker's taxonomy.
func (s *Store) Categories(ctx context.Context, trackerID int64) ([]model.Category, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT cat_id, newznab_id, name, parent_id FROM tracker_categories
		 WHERE tracker_id = ? ORDER BY cat_id`, trackerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Category
	for rows.Next() {
		var c model.Category
		if err := rows.Scan(&c.ID, &c.Newznab, &c.Name, &c.Parent); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ── Attribution ──────────────────────────────────────────────────────────

// SetTorrentTrackers replaces a torrent's announce list and re-runs
// attribution for it. The primary attribution is the first announce with a
// working status: that is the tracker whose rules actually bind you.
func (s *Store) SetTorrentTrackers(ctx context.Context, ref model.TorrentRef, list []model.TorrentTracker) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM torrent_trackers WHERE instance_id = ? AND infohash = ?`,
		ref.Instance, ref.Hash); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO torrent_trackers (instance_id, infohash, url, host, status, msg)
		VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, tr := range list {
		if _, err := stmt.ExecContext(ctx, ref.Instance, ref.Hash, tr.URL,
			NormaliseHost(tr.Host), tr.Status, tr.Message); err != nil {
			return fmt.Errorf("inserting announce: %w", err)
		}
	}

	trackerID, msg := s.resolveAttribution(ctx, tx, list)
	unreg := IsUnregistered(msg)
	if _, err := tx.ExecContext(ctx, `
		UPDATE torrents SET tracker_id = ?, tracker_msg = ?, unregistered = ?, trackers_at = ?
		WHERE instance_id = ? AND infohash = ?`,
		nullableID(trackerID), msg, unreg, now(), ref.Instance, ref.Hash); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpRevision()
	return nil
}

// resolveAttribution picks the tracker for a torrent, preferring an exact
// host match on a working announce, then any exact match, then a
// registrable-domain match which it records for next time.
func (s *Store) resolveAttribution(ctx context.Context, tx *sql.Tx, list []model.TorrentTracker) (int64, string) {
	var msg string
	var fallbackID int64

	lookup := func(host string) int64 {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT tracker_id FROM tracker_hosts WHERE host = ?`,
			NormaliseHost(host)).Scan(&id)
		if err != nil {
			return 0
		}
		return id
	}

	for _, tr := range list {
		if tr.Host == "" {
			continue
		}
		if tr.Message != "" && msg == "" {
			msg = tr.Message
		}
		id := lookup(tr.Host)
		if id == 0 {
			// Registrable-domain match against a known tracker host, so
			// announce.example.org resolves to the tracker known as
			// example.org. Recorded so it is an exact hit next time.
			if dom := RegistrableDomain(tr.Host); dom != "" {
				var candidate int64
				err := tx.QueryRowContext(ctx, `
					SELECT tracker_id FROM tracker_hosts
					WHERE host = ? OR host LIKE ? LIMIT 1`, dom, "%."+dom).Scan(&candidate)
				if err == nil && candidate != 0 {
					_, _ = tx.ExecContext(ctx,
						`INSERT INTO tracker_hosts (host, tracker_id) VALUES (?,?)
						 ON CONFLICT(host) DO NOTHING`, NormaliseHost(tr.Host), candidate)
					id = candidate
				}
			}
		}
		if id == 0 {
			continue
		}
		// Status 2 is "working" in qBittorrent's tracker status enum.
		if tr.Status == 2 {
			return id, tr.Message
		}
		if fallbackID == 0 {
			fallbackID = id
		}
	}
	return fallbackID, msg
}

// StaleAttributions returns torrents whose announce list has not been
// fetched recently, oldest first. The poller works through these on the
// slow cadence, since each needs a per-torrent call.
func (s *Store) StaleAttributions(ctx context.Context, instanceID int64, before int64, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT infohash FROM torrents
		WHERE instance_id = ? AND trackers_at < ?
		ORDER BY trackers_at ASC LIMIT ?`, instanceID, before, limit)
	if err != nil {
		return nil, fmt.Errorf("listing stale attributions: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// TorrentTrackers returns a torrent's announce list.
func (s *Store) TorrentTrackers(ctx context.Context, ref model.TorrentRef) ([]model.TorrentTracker, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT url, host, status, msg FROM torrent_trackers
		 WHERE instance_id = ? AND infohash = ? ORDER BY url`, ref.Instance, ref.Hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TorrentTracker
	for rows.Next() {
		var tr model.TorrentTracker
		if err := rows.Scan(&tr.URL, &tr.Host, &tr.Status, &tr.Message); err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, rows.Err()
}

// UnattributedHost is an announce host with no tracker, and how many
// torrents are waiting on it.
type UnattributedHost struct {
	Host     string `json:"host"`
	Torrents int64  `json:"torrents"`
}

// UnattributedHosts powers the "assign to a tracker?" prompt in settings:
// one click there resolves every torrent on that host.
func (s *Store) UnattributedHosts(ctx context.Context) ([]UnattributedHost, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tt.host, COUNT(DISTINCT tt.instance_id || ':' || tt.infohash) AS n
		FROM torrent_trackers tt
		LEFT JOIN tracker_hosts th ON th.host = tt.host
		WHERE th.host IS NULL AND tt.host != ''
		GROUP BY tt.host ORDER BY n DESC`)
	if err != nil {
		return nil, fmt.Errorf("listing unattributed hosts: %w", err)
	}
	defer rows.Close()
	var out []UnattributedHost
	for rows.Next() {
		var u UnattributedHost
		if err := rows.Scan(&u.Host, &u.Torrents); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ── Risk ─────────────────────────────────────────────────────────────────

// RiskUpdate is one computed risk verdict.
type RiskUpdate struct {
	Ref    model.TorrentRef
	Risk   string
	Reason string
}

// ApplyRisk writes computed risk states, touching only rows that changed.
func (s *Store) ApplyRisk(ctx context.Context, updates []RiskUpdate) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		UPDATE torrents SET risk = ?, risk_reason = ?
		WHERE instance_id = ? AND infohash = ? AND (risk != ? OR risk_reason != ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	changed := 0
	for _, u := range updates {
		res, err := stmt.ExecContext(ctx, u.Risk, u.Reason, u.Ref.Instance, u.Ref.Hash, u.Risk, u.Reason)
		if err != nil {
			return changed, fmt.Errorf("applying risk: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed++
		}
	}
	if err := tx.Commit(); err != nil {
		return changed, err
	}
	if changed > 0 {
		s.bumpRevision()
	}
	return changed, nil
}

// PolicyCandidates returns the torrents a risk pass needs to consider:
// everything attributed to a tracker that declares an obligation.
func (s *Store) PolicyCandidates(ctx context.Context) ([]model.Torrent, map[string]*model.Policy, error) {
	trackers, err := s.ListTrackers(ctx)
	if err != nil {
		return nil, nil, err
	}
	policies := map[string]*model.Policy{}
	var slugs []string
	for _, k := range trackers {
		if k.Policy.Tracked() {
			policies[k.Slug] = k.Policy
			slugs = append(slugs, k.Slug)
		}
	}
	if len(slugs) == 0 {
		return nil, policies, nil
	}
	args := make([]any, len(slugs))
	for i, s := range slugs {
		args[i] = s
	}
	rows, err := s.db.QueryContext(ctx,
		torrentSelect+` WHERE k.slug IN (`+placeholders(len(slugs))+`)`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("listing policy candidates: %w", err)
	}
	defer rows.Close()

	var out []model.Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, t)
	}
	return out, policies, rows.Err()
}

// ── Host helpers ─────────────────────────────────────────────────────────

// NormaliseHost lowercases a hostname and strips any port.
func NormaliseHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return ""
	}
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	return strings.Trim(h, "[]")
}

// HostFromAnnounce extracts the host from an announce URL. Announce URLs
// contain the tracker passkey, so only the host ever leaves this function.
func HostFromAnnounce(announce string) string {
	u, err := url.Parse(strings.TrimSpace(announce))
	if err != nil || u.Host == "" {
		return ""
	}
	return NormaliseHost(u.Hostname())
}

// RegistrableDomain returns the eTLD+1 of a host, which is what lets
// announce.example.org match a tracker Prowlarr knows as example.org.
func RegistrableDomain(host string) string {
	host = NormaliseHost(host)
	if host == "" {
		return ""
	}
	dom, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return dom
}

// unregisteredPhrases are the usual ways tracker software says a torrent is
// gone. The matched message is always shown verbatim next to the flag,
// because this heuristic can be wrong.
var unregisteredPhrases = []string{
	"unregistered torrent",
	"torrent not registered",
	"not registered with this tracker",
	"torrent not found",
	"unknown torrent",
	"info hash not found",
	"torrent has been deleted",
	"torrent is not authorized",
	"torrent not authorized for use on this tracker",
}

// IsUnregistered reports whether a tracker message means the torrent is
// dead on that tracker.
func IsUnregistered(msg string) bool {
	m := strings.ToLower(strings.TrimSpace(msg))
	if m == "" {
		return false
	}
	for _, p := range unregisteredPhrases {
		if strings.Contains(m, p) {
			return true
		}
	}
	return false
}

func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// TagUsage is one qBittorrent tag and how many of a tracker's torrents
// carry it.
type TagUsage struct {
	Tag      string `json:"tag"`
	Torrents int64  `json:"torrents"`
}

// CategoryUsage is one qBittorrent category a tracker's torrents sit in,
// with the tags in use within it.
type CategoryUsage struct {
	Category  string     `json:"category"`
	Torrents  int64      `json:"torrents"`
	SizeBytes int64      `json:"size_bytes"`
	Tags      []TagUsage `json:"tags"`
}

// TrackerUsage reports how a tracker's torrents are organised on the
// instances: which qBittorrent categories they sit in, and which tags
// appear within each. This is the counterpart to the tracker's Prowlarr
// taxonomy — what the tracker offers versus what you actually hold.
//
// The grouping is by (category, tags) pair rather than per torrent,
// because qBittorrent stores tags as one comma-separated string and those
// strings repeat heavily. Splitting them happens here, over the collapsed
// groups rather than over every row.
func (s *Store) TrackerUsage(ctx context.Context, trackerID int64) ([]CategoryUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT category, tags, COUNT(*), COALESCE(SUM(size),0)
		FROM torrents WHERE tracker_id = ?
		GROUP BY category, tags`, trackerID)
	if err != nil {
		return nil, fmt.Errorf("reading tracker usage: %w", err)
	}
	defer rows.Close()

	type acc struct {
		torrents, size int64
		tags           map[string]int64
	}
	byCategory := map[string]*acc{}
	var order []string

	for rows.Next() {
		var category, tags string
		var count, size int64
		if err := rows.Scan(&category, &tags, &count, &size); err != nil {
			return nil, err
		}
		entry, ok := byCategory[category]
		if !ok {
			entry = &acc{tags: map[string]int64{}}
			byCategory[category] = entry
			order = append(order, category)
		}
		entry.torrents += count
		entry.size += size
		for _, tag := range splitTags(tags) {
			entry.tags[tag] += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]CategoryUsage, 0, len(order))
	for _, category := range order {
		entry := byCategory[category]
		usage := CategoryUsage{
			Category: category, Torrents: entry.torrents, SizeBytes: entry.size,
			Tags: make([]TagUsage, 0, len(entry.tags)),
		}
		for tag, n := range entry.tags {
			usage.Tags = append(usage.Tags, TagUsage{Tag: tag, Torrents: n})
		}
		// Busiest tag first; ties alphabetically so the order is stable.
		sort.Slice(usage.Tags, func(i, j int) bool {
			if usage.Tags[i].Torrents != usage.Tags[j].Torrents {
				return usage.Tags[i].Torrents > usage.Tags[j].Torrents
			}
			return usage.Tags[i].Tag < usage.Tags[j].Tag
		})
		out = append(out, usage)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Torrents != out[j].Torrents {
			return out[i].Torrents > out[j].Torrents
		}
		return out[i].Category < out[j].Category
	})
	return out, nil
}
