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

// torrentSelect is the read shape: every column the API returns, plus the
// tracker join. cross_seed_count is filled separately, per page.
const torrentSelect = `
	SELECT t.instance_id, i.name, t.infohash, t.infohash_v2, t.name, t.size, t.progress,
	       t.state, t.state_group, t.dl_speed, t.up_speed, t.downloaded, t.uploaded,
	       t.ratio, t.eta_s, t.added_on, t.completion_on, t.seeding_time_s, t.category,
	       t.tags, t.save_path, t.tracker_msg, t.unregistered, t.risk, t.risk_reason,
	       t.stale, COALESCE(k.slug,''), COALESCE(k.name,''), COALESCE(n.body,''),
	       COALESCE(ct.layout_key,'')
	FROM torrents t
	JOIN instances i ON i.id = t.instance_id
	LEFT JOIN trackers k ON k.id = t.tracker_id
	LEFT JOIN notes n ON n.instance_id = t.instance_id AND n.infohash = t.infohash
	LEFT JOIN torrent_content ct ON ct.infohash = t.infohash`

func scanTorrent(sc interface{ Scan(...any) error }) (model.Torrent, error) {
	var (
		t                      model.Torrent
		tags, trackerMsg       string
		trackerSlug, trackerNm string
	)
	err := sc.Scan(&t.Instance, &t.InstanceName, &t.Hash, &t.HashV2, &t.Name, &t.Size,
		&t.Progress, &t.State, &t.StateGroup, &t.DlSpeed, &t.UpSpeed, &t.Downloaded,
		&t.Uploaded, &t.Ratio, &t.ETA, &t.AddedOn, &t.CompletionOn, &t.SeedingTime,
		&t.Category, &tags, &t.SavePath, &trackerMsg, &t.Unregistered, &t.Risk,
		&t.RiskReason, &t.Stale, &trackerSlug, &trackerNm, &t.Note, &t.ContentKey)
	if err != nil {
		return t, err
	}
	t.Tags = splitTags(tags)
	if trackerSlug != "" || trackerMsg != "" {
		t.Tracker = &model.TrackerRef{Slug: trackerSlug, Name: trackerNm, Message: trackerMsg}
	}
	return t, nil
}

// ── Writes from the poller ───────────────────────────────────────────────

// UpsertTorrents writes a batch of full torrent rows for one instance. The
// poller sends complete structs: it already holds the instance's full view
// in order to apply qBittorrent's partial sync deltas, so the store never
// has to read-modify-write.
func (s *Store) UpsertTorrents(ctx context.Context, instanceID int64, list []model.Torrent) error {
	if len(list) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO torrents (instance_id, infohash, infohash_v2, name, size, progress,
			state, state_group, dl_speed, up_speed, downloaded, uploaded, ratio, eta_s,
			added_on, completion_on, seeding_time_s, category, tags, save_path,
			first_seen_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(instance_id, infohash) DO UPDATE SET
			infohash_v2=excluded.infohash_v2, name=excluded.name, size=excluded.size,
			progress=excluded.progress, state=excluded.state,
			state_group=excluded.state_group, dl_speed=excluded.dl_speed,
			up_speed=excluded.up_speed, downloaded=excluded.downloaded,
			uploaded=excluded.uploaded, ratio=excluded.ratio, eta_s=excluded.eta_s,
			added_on=excluded.added_on, completion_on=excluded.completion_on,
			seeding_time_s=excluded.seeding_time_s, category=excluded.category,
			tags=excluded.tags, save_path=excluded.save_path, stale=0,
			updated_at=excluded.updated_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	ts := now()
	for _, t := range list {
		if _, err := stmt.ExecContext(ctx, instanceID, t.Hash, t.HashV2, t.Name, t.Size,
			t.Progress, t.State, model.StateGroup(t.State), t.DlSpeed, t.UpSpeed,
			t.Downloaded, t.Uploaded, t.Ratio, t.ETA, t.AddedOn, t.CompletionOn,
			t.SeedingTime, t.Category, strings.Join(t.Tags, ","), t.SavePath, ts, ts); err != nil {
			return fmt.Errorf("upserting torrent %s: %w", t.Hash, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpRevision()
	return nil
}

// DeleteTorrents removes mirrored rows that vanished from an instance.
func (s *Store) DeleteTorrents(ctx context.Context, instanceID int64, hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	args := make([]any, 0, len(hashes)+1)
	args = append(args, instanceID)
	for _, h := range hashes {
		args = append(args, h)
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM torrents WHERE instance_id = ? AND infohash IN (`+placeholders(len(hashes))+`)`,
		args...)
	if err != nil {
		return fmt.Errorf("deleting torrents: %w", err)
	}
	s.bumpRevision()
	return nil
}

// InstanceHashes returns every mirrored hash for an instance, which is how
// a full resync works out what disappeared while it was not looking.
func (s *Store) InstanceHashes(ctx context.Context, instanceID int64) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT infohash FROM torrents WHERE instance_id = ?`, instanceID)
	if err != nil {
		return nil, fmt.Errorf("listing hashes: %w", err)
	}
	defer rows.Close()

	out := map[string]struct{}{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}

// ── Reads ────────────────────────────────────────────────────────────────

// Filter is the query surface shared by the API, the SSE subscription and
// the CLI. A zero Filter matches everything.
type Filter struct {
	Query        string
	Instances    []int64
	Trackers     []string
	States       []string
	Groups       []string
	Categories   []string
	Tags         []string
	Risks        []string
	Unregistered *bool
	CrossSeed    *bool
	Stale        *bool
	RatioLT      *float64
	RatioGT      *float64
	AddedBefore  *int64
	AddedAfter   *int64
	// ContentKey scopes to one content group. It has deliberately no sort
	// column: nobody sorts by an opaque digest, and not adding one keeps
	// the parallel sortColumns/sortValue maps out of this entirely.
	ContentKey string
	Sort       string
	Limit      int
	Cursor     string
}

// sortColumns maps API sort names to columns. Anything not listed here is
// rejected rather than interpolated, which is also what keeps this
// injection-free.
var sortColumns = map[string]string{
	"name":         "t.name",
	"size":         "t.size",
	"progress":     "t.progress",
	"state":        "t.state_group",
	"dl_speed":     "t.dl_speed",
	"up_speed":     "t.up_speed",
	"downloaded":   "t.downloaded",
	"uploaded":     "t.uploaded",
	"ratio":        "t.ratio",
	"eta":          "t.eta_s",
	"added_on":     "t.added_on",
	"completion":   "t.completion_on",
	"seeding_time": "t.seeding_time_s",
	"category":     "t.category",
	"save_path":    "t.save_path",
	"risk":         "t.risk",
	"instance":     "i.name",
	"tracker":      "k.slug",
}

type cursor struct {
	V any    `json:"v"`
	I int64  `json:"i"`
	H string `json:"h"`
}

// where builds the shared predicate. It returns SQL starting with WHERE, or
// an empty string.
func (f Filter) where() (string, []any) {
	var cond []string
	var args []any

	add := func(sql string, vals ...any) {
		cond = append(cond, sql)
		args = append(args, vals...)
	}
	inInt := func(col string, vals []int64) {
		if len(vals) == 0 {
			return
		}
		ph := make([]any, len(vals))
		for i, v := range vals {
			ph[i] = v
		}
		add(col+" IN ("+placeholders(len(vals))+")", ph...)
	}
	inStr := func(col string, vals []string) {
		if len(vals) == 0 {
			return
		}
		ph := make([]any, len(vals))
		for i, v := range vals {
			ph[i] = v
		}
		add(col+" IN ("+placeholders(len(vals))+")", ph...)
	}

	if q := strings.TrimSpace(f.Query); q != "" {
		// FTS5 for multi-token queries; LIKE for short fragments, where a
		// prefix match is what the user actually means.
		if len(q) < 3 || strings.ContainsAny(q, `"*`) {
			add("t.name LIKE ?", "%"+q+"%")
		} else {
			add("t.rowid IN (SELECT rowid FROM torrents_fts WHERE torrents_fts MATCH ?)",
				ftsQuery(q))
		}
	}
	inInt("t.instance_id", f.Instances)
	inStr("k.slug", f.Trackers)
	inStr("t.state", f.States)
	inStr("t.state_group", f.Groups)
	inStr("t.category", f.Categories)
	inStr("t.risk", f.Risks)

	for _, tag := range f.Tags {
		add("(','||t.tags||',') LIKE ?", "%,"+tag+",%")
	}
	if f.Unregistered != nil {
		add("t.unregistered = ?", *f.Unregistered)
	}
	if f.Stale != nil {
		add("t.stale = ?", *f.Stale)
	}
	if f.CrossSeed != nil {
		op := "IN"
		if !*f.CrossSeed {
			op = "NOT IN"
		}
		add("t.infohash " + op + " (SELECT infohash FROM torrents GROUP BY infohash HAVING COUNT(*) > 1)")
	}
	if f.ContentKey != "" {
		add("ct.layout_key = ?", f.ContentKey)
	}
	if f.RatioLT != nil {
		add("t.ratio < ?", *f.RatioLT)
	}
	if f.RatioGT != nil {
		add("t.ratio > ?", *f.RatioGT)
	}
	if f.AddedBefore != nil {
		add("t.added_on < ?", *f.AddedBefore)
	}
	if f.AddedAfter != nil {
		add("t.added_on > ?", *f.AddedAfter)
	}
	if len(cond) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(cond, " AND "), args
}

// ftsQuery turns user input into a safe FTS5 prefix query. Each token is
// quoted, so punctuation in release names cannot become FTS syntax.
func ftsQuery(q string) string {
	fields := strings.Fields(q)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ReplaceAll(f, `"`, "")
		if f == "" {
			continue
		}
		out = append(out, `"`+f+`"*`)
	}
	if len(out) == 0 {
		return `""`
	}
	return strings.Join(out, " AND ")
}

// TorrentPage is one page of results plus what the UI needs to page on.
type TorrentPage struct {
	Items      []model.Torrent
	NextCursor string
	Total      int64
	Revision   int64
}

// QueryTorrents runs the main read: filter, sort, keyset-paginate.
func (s *Store) QueryTorrents(ctx context.Context, f Filter) (TorrentPage, error) {
	page := TorrentPage{Revision: s.Revision()}

	col, desc, err := resolveSort(f.Sort)
	if err != nil {
		return page, err
	}
	whereSQL, args := f.where()

	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM torrents t
		 JOIN instances i ON i.id = t.instance_id
		 LEFT JOIN trackers k ON k.id = t.tracker_id
		 LEFT JOIN torrent_content ct ON ct.infohash = t.infohash`+whereSQL, args...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("counting torrents: %w", err)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	q := torrentSelect + whereSQL
	if f.Cursor != "" {
		cur, err := decodeCursor(f.Cursor)
		if err != nil {
			return page, err
		}
		cmp := ">"
		if desc {
			cmp = "<"
		}
		// Keyset comparison on (sort column, instance, hash). The tuple is
		// unique, so pages cannot repeat or skip a row.
		clause := fmt.Sprintf(
			"(%[1]s %[2]s ? OR (%[1]s = ? AND (t.instance_id %[2]s ? OR (t.instance_id = ? AND t.infohash %[2]s ?))))",
			col, cmp)
		if whereSQL == "" {
			q += " WHERE " + clause
		} else {
			q += " AND " + clause
		}
		args = append(args, cur.V, cur.V, cur.I, cur.I, cur.H)
	}

	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	q += fmt.Sprintf(" ORDER BY %s %s, t.instance_id %s, t.infohash %s LIMIT ?",
		col, dir, dir, dir)
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return page, fmt.Errorf("querying torrents: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return page, fmt.Errorf("scanning torrent: %w", err)
		}
		page.Items = append(page.Items, t)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}

	if len(page.Items) > limit {
		last := page.Items[limit-1]
		page.Items = page.Items[:limit]
		page.NextCursor = encodeCursor(cursor{V: sortValue(last, f.Sort), I: last.Instance, H: last.Hash})
	}
	if err := s.attachCrossSeed(ctx, page.Items); err != nil {
		return page, err
	}
	return page, nil
}

func resolveSort(sort string) (col string, desc bool, err error) {
	if sort == "" {
		sort = "-added_on"
	}
	if strings.HasPrefix(sort, "-") {
		desc, sort = true, sort[1:]
	}
	col, ok := sortColumns[sort]
	if !ok {
		return "", false, fmt.Errorf("unknown sort field %q", sort)
	}
	return col, desc, nil
}

// sortValue extracts the value the cursor must carry for a given sort.
func sortValue(t model.Torrent, sort string) any {
	sort = strings.TrimPrefix(sort, "-")
	switch sort {
	case "name":
		return t.Name
	case "size":
		return t.Size
	case "progress":
		return t.Progress
	case "state":
		return t.StateGroup
	case "dl_speed":
		return t.DlSpeed
	case "up_speed":
		return t.UpSpeed
	case "downloaded":
		return t.Downloaded
	case "uploaded":
		return t.Uploaded
	case "ratio":
		return t.Ratio
	case "eta":
		return t.ETA
	case "completion":
		return t.CompletionOn
	case "seeding_time":
		return t.SeedingTime
	case "category":
		return t.Category
	case "save_path":
		return t.SavePath
	case "risk":
		return t.Risk
	case "instance":
		return t.InstanceName
	case "tracker":
		if t.Tracker != nil {
			return t.Tracker.Slug
		}
		return ""
	default:
		return t.AddedOn
	}
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return c, fmt.Errorf("invalid cursor: %w", err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("invalid cursor: %w", err)
	}
	return c, nil
}

// attachCrossSeed fills cross_seed_count for a page. Doing it per page,
// against the infohash index, keeps the main query from carrying a
// correlated subquery for 100k rows.
func (s *Store) attachCrossSeed(ctx context.Context, items []model.Torrent) error {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	args := make([]any, 0, len(items))
	for _, t := range items {
		if _, ok := seen[t.Hash]; ok {
			continue
		}
		seen[t.Hash] = struct{}{}
		args = append(args, t.Hash)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT infohash, COUNT(*) FROM torrents WHERE infohash IN (`+placeholders(len(args))+
			`) GROUP BY infohash`, args...)
	if err != nil {
		return fmt.Errorf("cross-seed counts: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int, len(args))
	for rows.Next() {
		var h string
		var n int
		if err := rows.Scan(&h, &n); err != nil {
			return err
		}
		counts[h] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		items[i].CrossSeed = counts[items[i].Hash]
	}
	return nil
}

// GetTorrent reads one torrent by its identity.
func (s *Store) GetTorrent(ctx context.Context, ref model.TorrentRef) (model.Torrent, error) {
	row := s.db.QueryRowContext(ctx,
		torrentSelect+` WHERE t.instance_id = ? AND t.infohash = ?`, ref.Instance, ref.Hash)
	t, err := scanTorrent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM torrents WHERE infohash = ?`, t.Hash).Scan(&n); err != nil {
		return t, fmt.Errorf("cross-seed count: %w", err)
	}
	t.CrossSeed = n
	return t, nil
}

// ExistingRefs filters a list of refs down to those actually mirrored,
// returning the missing ones separately. Every write path calls this first:
// an unknown target fails the request before anything is sent to an
// instance.
func (s *Store) ExistingRefs(ctx context.Context, refs []model.TorrentRef) (found, missing []model.TorrentRef, err error) {
	for _, r := range refs {
		var one int
		err := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM torrents WHERE instance_id = ? AND infohash = ?`, r.Instance, r.Hash).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing = append(missing, r)
		case err != nil:
			return nil, nil, fmt.Errorf("checking target: %w", err)
		default:
			found = append(found, r)
		}
	}
	return found, missing, nil
}

// CrossSeedInstances lists which instances already hold a hash, used to
// offer cross-seeding instead of a duplicate add.
func (s *Store) CrossSeedInstances(ctx context.Context, hash string) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT instance_id FROM torrents WHERE infohash = ?`, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetNote stores an operator annotation. An empty body deletes it.
func (s *Store) SetNote(ctx context.Context, ref model.TorrentRef, body string) error {
	if strings.TrimSpace(body) == "" {
		_, err := s.db.ExecContext(ctx,
			`DELETE FROM notes WHERE instance_id = ? AND infohash = ?`, ref.Instance, ref.Hash)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO notes (instance_id, infohash, body, updated_at) VALUES (?,?,?,?)
		ON CONFLICT(instance_id, infohash) DO UPDATE SET body=excluded.body,
			updated_at=excluded.updated_at`,
		ref.Instance, ref.Hash, body, now())
	return err
}

// Matches evaluates a filter in memory, which is what lets the SSE hub
// decide per connection whether a change is worth sending without going
// back to the database for every subscriber on every delta.
//
// It is an approximation in exactly one place: the text query becomes a
// case-insensitive substring test rather than an FTS5 match. The cost of
// being wrong is a spurious row in a live update, which the client
// reconciles on its next full fetch.
func (f Filter) Matches(t model.Torrent) bool {
	if q := strings.TrimSpace(f.Query); q != "" {
		if !strings.Contains(strings.ToLower(t.Name), strings.ToLower(q)) {
			return false
		}
	}
	if len(f.Instances) > 0 && !containsInt(f.Instances, t.Instance) {
		return false
	}
	if len(f.Trackers) > 0 {
		slug := ""
		if t.Tracker != nil {
			slug = t.Tracker.Slug
		}
		if !containsStr(f.Trackers, slug) {
			return false
		}
	}
	if len(f.States) > 0 && !containsStr(f.States, t.State) {
		return false
	}
	if len(f.Groups) > 0 && !containsStr(f.Groups, t.StateGroup) {
		return false
	}
	if len(f.Categories) > 0 && !containsStr(f.Categories, t.Category) {
		return false
	}
	if len(f.Risks) > 0 && !containsStr(f.Risks, t.Risk) {
		return false
	}
	for _, tag := range f.Tags {
		if !containsStr(t.Tags, tag) {
			return false
		}
	}
	if f.Unregistered != nil && *f.Unregistered != t.Unregistered {
		return false
	}
	if f.Stale != nil && *f.Stale != t.Stale {
		return false
	}
	if f.CrossSeed != nil && *f.CrossSeed != (t.CrossSeed > 1) {
		return false
	}
	if f.ContentKey != "" && f.ContentKey != t.ContentKey {
		return false
	}
	if f.RatioLT != nil && !(t.Ratio < *f.RatioLT) {
		return false
	}
	if f.RatioGT != nil && !(t.Ratio > *f.RatioGT) {
		return false
	}
	if f.AddedBefore != nil && !(t.AddedOn < *f.AddedBefore) {
		return false
	}
	if f.AddedAfter != nil && !(t.AddedOn > *f.AddedAfter) {
		return false
	}
	return true
}

func containsInt(list []int64, v int64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func containsStr(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// TorrentsByHashes reads enriched rows for a set of hashes on one
// instance. The poller calls this after upserting so the change set it
// publishes carries tracker attribution and risk, which live only in the
// database and which subscribers filter on.
func (s *Store) TorrentsByHashes(ctx context.Context, instanceID int64, hashes []string) ([]model.Torrent, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(hashes)+1)
	args = append(args, instanceID)
	for _, h := range hashes {
		args = append(args, h)
	}
	rows, err := s.db.QueryContext(ctx,
		torrentSelect+` WHERE t.instance_id = ? AND t.infohash IN (`+placeholders(len(hashes))+`)`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("reading torrents by hash: %w", err)
	}
	defer rows.Close()

	var out []model.Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.attachCrossSeed(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// FindBySize returns every torrent of exactly this size, which is the
// cheap first half of same-content cross-seed detection. The expensive
// half — comparing normalised release names — happens in Go on this much
// smaller set.
func (s *Store) FindBySize(ctx context.Context, size int64) ([]model.Torrent, error) {
	if size <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, torrentSelect+` WHERE t.size = ?`, size)
	if err != nil {
		return nil, fmt.Errorf("finding torrents by size: %w", err)
	}
	defer rows.Close()

	var out []model.Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
