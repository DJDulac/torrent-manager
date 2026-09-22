package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sblah/torrent-manager/internal/model"
)

// ── The scan ─────────────────────────────────────────────────────────────

// ScanCandidate is one infohash still to be looked at, with an instance
// known to hold it.
type ScanCandidate struct {
	Hash     string
	Instance int64
}

// NextScanBatch walks the infohash key space forward from a cursor,
// returning torrents whose identity is unknown, stale or due for a retry.
//
// It is a sweep rather than an oldest-first queue because the rows live in
// torrent_content while the work list lives in torrents: walking
// idx_torrents_infohash from a cursor is one forward index scan, and the
// cursor is the only progress state that has to survive a restart.
//
// The returned cursor is the last hash examined. Fewer rows than `limit`
// means the sweep reached the end.
func (s *Store) NextScanBatch(ctx context.Context, cursor string, algo, maxAttempts int, now int64, limit int) ([]ScanCandidate, string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.infohash, MIN(t.instance_id)
		FROM torrents t
		LEFT JOIN torrent_content c ON c.infohash = t.infohash
		WHERE t.infohash > ?
		  AND (c.infohash IS NULL
		       OR c.algo < ?
		       OR (c.status = 'retry' AND c.next_attempt_at <= ? AND c.attempts < ?))
		GROUP BY t.infohash
		ORDER BY t.infohash
		LIMIT ?`, cursor, algo, now, maxAttempts, limit)
	if err != nil {
		return nil, cursor, fmt.Errorf("listing scan candidates: %w", err)
	}
	defer rows.Close()

	var out []ScanCandidate
	next := cursor
	for rows.Next() {
		var c ScanCandidate
		if err := rows.Scan(&c.Hash, &c.Instance); err != nil {
			return nil, cursor, err
		}
		out = append(out, c)
		next = c.Hash
	}
	return out, next, rows.Err()
}

// SaveContent records one torrent's identity.
func (s *Store) SaveContent(ctx context.Context, c model.Content) error {
	if len(c.LastError) > 300 {
		c.LastError = c.LastError[:300]
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO torrent_content (infohash, status, algo, layout_key, loose_key,
			piece_digest, piece_length, file_count, content_size, private, base_name,
			attempts, last_error, scanned_at, next_attempt_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(infohash) DO UPDATE SET
			status=excluded.status, algo=excluded.algo, layout_key=excluded.layout_key,
			loose_key=excluded.loose_key, piece_digest=excluded.piece_digest,
			piece_length=excluded.piece_length, file_count=excluded.file_count,
			content_size=excluded.content_size, private=excluded.private,
			base_name=excluded.base_name, attempts=excluded.attempts,
			last_error=excluded.last_error, scanned_at=excluded.scanned_at,
			next_attempt_at=excluded.next_attempt_at`,
		c.InfoHash, c.Status, c.Algo, c.LayoutKey, c.LooseKey, c.PieceDigest,
		c.PieceLength, c.FileCount, c.ContentSize, c.Private, c.BaseName,
		c.Attempts, c.LastError, c.ScannedAt, nextAttempt(c))
	if err != nil {
		return fmt.Errorf("saving content identity: %w", err)
	}
	s.bumpRevision()
	return nil
}

// nextAttempt is carried on the model only as Attempts; the schedule is
// computed by the scanner and passed through LastError-free rows as 0.
func nextAttempt(c model.Content) int64 {
	if c.Status != model.ContentRetry {
		return 0
	}
	return c.ScannedAt + retryDelay(c.Attempts)
}

// retryDelay backs off exponentially, capped at a day: a torrent whose
// export keeps failing must not be retried every sweep forever.
func retryDelay(attempts int) int64 {
	delay := int64(3600)
	for i := 1; i < attempts && delay < 86400; i++ {
		delay *= 2
	}
	if delay > 86400 {
		delay = 86400
	}
	return delay
}

// ContentFor reads one torrent's identity.
func (s *Store) ContentFor(ctx context.Context, hash string) (model.Content, error) {
	var c model.Content
	err := s.db.QueryRowContext(ctx, `
		SELECT infohash, status, algo, layout_key, loose_key, piece_digest,
		       piece_length, file_count, content_size, private, base_name,
		       attempts, last_error, scanned_at
		FROM torrent_content WHERE infohash = ?`, hash).
		Scan(&c.InfoHash, &c.Status, &c.Algo, &c.LayoutKey, &c.LooseKey, &c.PieceDigest,
			&c.PieceLength, &c.FileCount, &c.ContentSize, &c.Private, &c.BaseName,
			&c.Attempts, &c.LastError, &c.ScannedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// RearmContent puts rows back in the queue. With no hashes it re-arms
// everything, which is what a key-algorithm change needs.
func (s *Store) RearmContent(ctx context.Context, hashes []string) (int64, error) {
	query := `UPDATE torrent_content SET status='retry', attempts=0, next_attempt_at=0, algo=0`
	var args []any
	if len(hashes) > 0 {
		query += ` WHERE infohash IN (` + placeholders(len(hashes)) + `)`
		for _, h := range hashes {
			args = append(args, h)
		}
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("re-arming content: %w", err)
	}
	n, _ := res.RowsAffected()
	s.bumpRevision()
	return n, nil
}

// PruneOrphanContent drops identities for torrents no longer mirrored
// anywhere. Called by the nightly maintenance pass.
func (s *Store) PruneOrphanContent(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM torrent_content
		WHERE infohash NOT IN (SELECT infohash FROM torrents)`)
	if err != nil {
		return 0, fmt.Errorf("pruning orphan content: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ── Scan state ───────────────────────────────────────────────────────────

// ScanState reads the persisted scan progress.
func (s *Store) ScanState(ctx context.Context) (model.ScanState, error) {
	var st model.ScanState
	err := s.db.QueryRowContext(ctx, `
		SELECT cursor, paused, sweep, sweep_started, last_run_at, scanned_total
		FROM content_scan WHERE id = 1`).
		Scan(&st.Cursor, &st.Paused, &st.Sweep, &st.SweepStarted, &st.LastRunAt, &st.ScannedTotal)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	return st, err
}

// SaveScanProgress advances the cursor and the counters.
func (s *Store) SaveScanProgress(ctx context.Context, cursor string, sweep int, sweepStarted int64, done int) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE content_scan
		SET cursor=?, sweep=?, sweep_started=?, last_run_at=?, updated_at=?,
		    scanned_total = scanned_total + ?
		WHERE id = 1`, cursor, sweep, sweepStarted, now(), now(), done)
	if err != nil {
		return fmt.Errorf("saving scan progress: %w", err)
	}
	return nil
}

// SetScanPaused persists the pause flag. It is a row rather than process
// state because `tm content pause` has to stop a scan running inside a
// separate `tm serve`; the two share only this database.
func (s *Store) SetScanPaused(ctx context.Context, paused bool) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE content_scan SET paused=?, updated_at=? WHERE id = 1`, paused, now())
	if err != nil {
		return fmt.Errorf("setting scan pause: %w", err)
	}
	s.bumpRevision()
	return nil
}

// ScanProgress is the scan's state plus the counts behind it.
type ScanProgress struct {
	model.ScanState

	Torrents    int64 `json:"torrents"`
	Hashes      int64 `json:"hashes"`
	Scanned     int64 `json:"scanned"`
	Pending     int64 `json:"pending"`
	Retry       int64 `json:"retry"`
	Unsupported int64 `json:"unsupported"`
	Groups      int64 `json:"groups"`
}

// Done reports whether the sweep has nothing left to look at.
func (p ScanProgress) Done() bool { return p.Pending == 0 }

// ScanProgress counts what is done and what is left.
func (s *Store) ScanProgress(ctx context.Context) (ScanProgress, error) {
	var p ScanProgress

	state, err := s.ScanState(ctx)
	if err != nil {
		return p, err
	}
	p.ScanState = state

	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COUNT(DISTINCT infohash) FROM torrents`).
		Scan(&p.Torrents, &p.Hashes); err != nil {
		return p, fmt.Errorf("counting torrents: %w", err)
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE WHEN c.status = 'ok' THEN 1 ELSE 0 END),0),
		       COALESCE(SUM(CASE WHEN c.status = 'retry' THEN 1 ELSE 0 END),0),
		       COALESCE(SUM(CASE WHEN c.status = 'unsupported' THEN 1 ELSE 0 END),0)
		FROM torrent_content c
		WHERE c.infohash IN (SELECT infohash FROM torrents)`).
		Scan(&p.Scanned, &p.Retry, &p.Unsupported)
	if err != nil {
		return p, fmt.Errorf("counting scanned content: %w", err)
	}
	p.Pending = p.Hashes - p.Scanned - p.Unsupported
	if p.Pending < 0 {
		p.Pending = 0
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT layout_key FROM torrent_content
			WHERE status = 'ok' AND layout_key != ''
			  AND infohash IN (SELECT infohash FROM torrents)
			GROUP BY layout_key HAVING COUNT(*) > 1
		)`).Scan(&p.Groups); err != nil {
		return p, err
	}
	return p, nil
}

// ── Groups ───────────────────────────────────────────────────────────────

// GroupFilter scopes a group listing.
type GroupFilter struct {
	// MinHashes defaults to 2 — content on only one torrent is not yet a
	// group worth listing.
	MinHashes   int
	MissingOnly bool
	Query       string
	Tracker     string
	Limit       int
	Cursor      string
}

// GroupPage is one page of groups.
type GroupPage struct {
	Items      []model.ContentGroup `json:"items"`
	NextCursor string               `json:"next_cursor,omitempty"`
	Total      int64                `json:"total"`
	Revision   int64                `json:"revision"`
}

// groupSelect aggregates one row per layout key.
//
// Counts are DISTINCT on purpose: `members` counts (instance, infohash)
// pairs and `hashes` counts infohashes, and the two differ whenever the
// same torrent sits on two instances.
const groupSelect = `
	SELECT c.layout_key,
	       MIN(t.name),
	       MAX(c.content_size),
	       MAX(c.file_count),
	       COUNT(*),
	       COUNT(DISTINCT t.infohash),
	       COUNT(DISTINCT NULLIF(c.piece_digest,'')),
	       COALESCE(SUM(CASE WHEN t.trackers_at = 0 THEN 1 ELSE 0 END),0)
	FROM torrent_content c
	JOIN torrents t ON t.infohash = c.infohash
	WHERE c.status = 'ok' AND c.layout_key != ''`

// ContentGroups lists groups, newest-largest first.
//
// The order is (content_size DESC, layout_key ASC): the size is what a
// reader actually scans for, and the key breaks ties. The pair is unique,
// which is what keeps keyset pages from repeating or skipping a group.
func (s *Store) ContentGroups(ctx context.Context, f GroupFilter) (GroupPage, error) {
	page := GroupPage{Revision: s.Revision()}

	where, args := f.groupWhere()
	having, havingArgs := f.groupHaving()

	countArgs := append(append([]any{}, args...), havingArgs...)
	countQuery := `SELECT COUNT(*) FROM (` + groupSelect + where +
		` GROUP BY c.layout_key` + having + `)`
	if err := s.db.QueryRowContext(ctx, countQuery, countArgs...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("counting groups: %w", err)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	query := groupSelect + where
	if f.Cursor != "" {
		cur, err := decodeGroupCursor(f.Cursor)
		if err != nil {
			return page, err
		}
		// Descending on size, ascending on the key tiebreaker.
		query += ` AND (c.content_size < ? OR (c.content_size = ? AND c.layout_key > ?))`
		args = append(args, cur.Size, cur.Size, cur.Key)
	}
	args = append(args, havingArgs...)
	query += ` GROUP BY c.layout_key` + having +
		` ORDER BY MAX(c.content_size) DESC, c.layout_key ASC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return page, fmt.Errorf("listing groups: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, g)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}

	if len(page.Items) > limit {
		last := page.Items[limit-1]
		page.NextCursor = encodeGroupCursor(groupCursor{Size: last.ContentSize, Key: last.Key})
		page.Items = page.Items[:limit]
	}
	if err := s.attachGroupTrackers(ctx, page.Items); err != nil {
		return page, err
	}
	return page, nil
}

func scanGroup(sc interface{ Scan(...any) error }) (model.ContentGroup, error) {
	var g model.ContentGroup
	err := sc.Scan(&g.Key, &g.SampleName, &g.ContentSize, &g.FileCount,
		&g.Members, &g.Hashes, &g.Variants, &g.Unattributed)
	if err != nil {
		return g, fmt.Errorf("scanning group: %w", err)
	}
	// One distinct digest across the whole group means every member proved
	// identical. More means at least one could not be proven — which is
	// not the same as being different.
	g.Verified = g.Variants == 1 && g.Hashes > 1
	return g, nil
}

func (f GroupFilter) groupWhere() (string, []any) {
	var conds []string
	var args []any

	if q := strings.TrimSpace(f.Query); q != "" {
		conds = append(conds, "t.name LIKE ?")
		args = append(args, "%"+q+"%")
	}
	if f.Tracker != "" {
		conds = append(conds, `c.layout_key IN (
			SELECT c2.layout_key FROM torrent_content c2
			JOIN torrents t2 ON t2.infohash = c2.infohash
			JOIN trackers k2 ON k2.id = t2.tracker_id
			WHERE k2.slug = ?)`)
		args = append(args, f.Tracker)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(conds, " AND "), args
}

func (f GroupFilter) groupHaving() (string, []any) {
	min := f.MinHashes
	if min <= 0 {
		min = 2
	}
	having := " HAVING COUNT(DISTINCT t.infohash) >= ?"
	args := []any{min}

	if f.MissingOnly {
		// Absent from at least one tracker in the denominator. The
		// denominator is defined by uploadTargets below, and is
		// deliberately not every tracker in the database.
		having += ` AND COUNT(DISTINCT t.tracker_id) < (
			SELECT COUNT(*) FROM trackers k WHERE EXISTS (
				SELECT 1 FROM torrents t3 WHERE t3.tracker_id = k.id)
			   OR EXISTS (SELECT 1 FROM tracker_policies p WHERE p.tracker_id = k.id))`
	}
	return having, args
}

// attachGroupTrackers fills in which trackers hold each group's content
// and which are missing it — one query for the page, in the shape
// attachCrossSeed established, rather than one query per group.
func (s *Store) attachGroupTrackers(ctx context.Context, groups []model.ContentGroup) error {
	if len(groups) == 0 {
		return nil
	}
	targets, err := s.UploadTargets(ctx)
	if err != nil {
		return err
	}

	args := make([]any, 0, len(groups))
	for _, g := range groups {
		args = append(args, g.Key)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.layout_key, k.slug
		FROM torrent_content c
		JOIN torrents t ON t.infohash = c.infohash
		JOIN trackers k ON k.id = t.tracker_id
		WHERE c.layout_key IN (`+placeholders(len(args))+`)
		GROUP BY c.layout_key, k.slug`, args...)
	if err != nil {
		return fmt.Errorf("reading group trackers: %w", err)
	}
	defer rows.Close()

	present := map[string]map[string]struct{}{}
	for rows.Next() {
		var key, slug string
		if err := rows.Scan(&key, &slug); err != nil {
			return err
		}
		if present[key] == nil {
			present[key] = map[string]struct{}{}
		}
		present[key][slug] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for i := range groups {
		on := present[groups[i].Key]
		groups[i].On = []model.TrackerRef{}
		groups[i].MissingFrom = []model.TrackerRef{}
		for _, tracker := range targets {
			if _, ok := on[tracker.Slug]; ok {
				groups[i].On = append(groups[i].On, tracker)
			} else {
				groups[i].MissingFrom = append(groups[i].MissingFrom, tracker)
			}
		}
	}
	return nil
}

// UploadTargets is the denominator for "which trackers is this content
// missing from": the trackers this operator plausibly has an account on.
//
// Every tracker in the database is the wrong answer — after a Prowlarr
// sync that is every indexer Prowlarr knows about, most of which you have
// no account on, and every group would show a wall of false "missing"
// chips. Trackers with a declared policy only is also wrong: most
// operators never fill policies in, so the denominator would usually be
// empty and the feature would look broken.
//
// Holding a torrent OR having declared a policy covers both "I seed here"
// and "I care about here", and needs no new configuration.
func (s *Store) UploadTargets(ctx context.Context) ([]model.TrackerRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT k.slug, k.name FROM trackers k
		WHERE EXISTS (SELECT 1 FROM torrents t WHERE t.tracker_id = k.id)
		   OR EXISTS (SELECT 1 FROM tracker_policies p WHERE p.tracker_id = k.id)
		ORDER BY k.name`)
	if err != nil {
		return nil, fmt.Errorf("listing upload targets: %w", err)
	}
	defer rows.Close()

	var out []model.TrackerRef
	for rows.Next() {
		var t model.TrackerRef
		if err := rows.Scan(&t.Slug, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ContentGroupDetail is one group with its members and its near misses.
type ContentGroupDetail struct {
	model.ContentGroup

	Torrents []model.ContentMember `json:"torrents"`
	Related  []model.ContentMember `json:"related"`
}

// ContentGroup reads one group in full.
func (s *Store) ContentGroup(ctx context.Context, key string) (ContentGroupDetail, error) {
	var out ContentGroupDetail

	row := s.db.QueryRowContext(ctx,
		groupSelect+` AND c.layout_key = ? GROUP BY c.layout_key`, key)
	g, err := scanGroup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	out.ContentGroup = g

	list := []model.ContentGroup{out.ContentGroup}
	if err := s.attachGroupTrackers(ctx, list); err != nil {
		return out, err
	}
	out.ContentGroup = list[0]

	out.Torrents, err = s.contentMembers(ctx, `c.layout_key = ?`, key)
	if err != nil {
		return out, err
	}
	markVariants(out.Torrents)

	// Near misses: the same shape, a different layout. These are the
	// "minor difference" cases — an extra file, a resized one, a renamed
	// single file — which are exactly what gets an upload rejected.
	loose, err := s.looseKeyFor(ctx, key)
	if err != nil {
		return out, err
	}
	if loose != "" {
		out.Related, err = s.contentMembers(ctx,
			`c.loose_key = ? AND c.layout_key != ?`, loose, key)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Store) looseKeyFor(ctx context.Context, layoutKey string) (string, error) {
	var loose string
	err := s.db.QueryRowContext(ctx,
		`SELECT loose_key FROM torrent_content WHERE layout_key = ? LIMIT 1`, layoutKey).
		Scan(&loose)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return loose, err
}

// contentMembers reads the torrents whose identity matches a predicate.
//
// It reuses torrentSelect unchanged and fills the piece digests in a
// second pass, in the shape attachCrossSeed established. Splicing extra
// columns into the shared read constant would have worked today and broken
// silently the next time that constant's column order changed.
func (s *Store) contentMembers(ctx context.Context, cond string, args ...any) ([]model.ContentMember, error) {
	rows, err := s.db.QueryContext(ctx, torrentSelect+
		` WHERE t.infohash IN (SELECT c.infohash FROM torrent_content c WHERE `+cond+`)`+
		` ORDER BY i.name, t.name`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading group members: %w", err)
	}
	defer rows.Close()

	var torrents []model.Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, err
		}
		torrents = append(torrents, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachCrossSeed(ctx, torrents); err != nil {
		return nil, err
	}

	digests, err := s.pieceDigests(ctx, torrents)
	if err != nil {
		return nil, err
	}
	out := make([]model.ContentMember, 0, len(torrents))
	for _, t := range torrents {
		out = append(out, model.ContentMember{Torrent: t, PieceDigest: digests[t.Hash]})
	}
	return out, nil
}

// pieceDigests reads the digests for a page of torrents in one query.
func (s *Store) pieceDigests(ctx context.Context, torrents []model.Torrent) (map[string]string, error) {
	out := map[string]string{}
	if len(torrents) == 0 {
		return out, nil
	}
	seen := map[string]struct{}{}
	args := make([]any, 0, len(torrents))
	for _, t := range torrents {
		if _, dup := seen[t.Hash]; dup {
			continue
		}
		seen[t.Hash] = struct{}{}
		args = append(args, t.Hash)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT infohash, piece_digest FROM torrent_content WHERE infohash IN (`+
			placeholders(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading piece digests: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var hash, digest string
		if err := rows.Scan(&hash, &digest); err != nil {
			return nil, err
		}
		out[hash] = digest
	}
	return out, rows.Err()
}

// markVariants partitions members by piece digest.
//
// Verification is a pairwise property, not an absolute one: a member is
// proven identical *to the members sharing its digest*. A member alone in
// its variant is unproven, never "different" — a different piece length
// hashes identical bytes differently.
func markVariants(members []model.ContentMember) {
	index := map[string]int{}
	counts := map[string]int{}
	for _, m := range members {
		if m.PieceDigest == "" {
			continue
		}
		if _, ok := index[m.PieceDigest]; !ok {
			index[m.PieceDigest] = len(index)
		}
		counts[m.PieceDigest]++
	}
	for i := range members {
		digest := members[i].PieceDigest
		if digest == "" {
			members[i].Variant = -1
			continue
		}
		members[i].Variant = index[digest]
		members[i].Verified = counts[digest] > 1
	}
}

// ── Cursors ──────────────────────────────────────────────────────────────

type groupCursor struct {
	Size int64  `json:"s"`
	Key  string `json:"k"`
}

func encodeGroupCursor(c groupCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeGroupCursor(s string) (groupCursor, error) {
	var c groupCursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return c, fmt.Errorf("invalid cursor: %w", err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("invalid cursor: %w", err)
	}
	return c, nil
}
