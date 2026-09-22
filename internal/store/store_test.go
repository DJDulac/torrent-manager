package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/secret"
)

// newTestStore opens a real database in a temp file rather than :memory:,
// because WAL behaviour and the busy timeout are part of what is tested.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	box, err := secret.New(secret.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), Options{
		Path: filepath.Join(t.TempDir(), "tm.db"),
		Log:  zerolog.Nop(),
		Box:  box,
	})
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsApplyCleanly(t *testing.T) {
	s := newTestStore(t)
	applied, available, pending, err := s.SchemaStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if applied != available || len(pending) != 0 {
		t.Fatalf("applied=%d available=%d pending=%v", applied, available, pending)
	}
}

func TestMigrateRefusesDowngrade(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// Pretend the database was written by a newer binary.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (9999)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err == nil {
		t.Fatal("expected a downgrade to be refused")
	}
}

func seedInstance(t *testing.T, s *Store, name string) model.Instance {
	t.Helper()
	in, err := s.CreateInstance(context.Background(), model.Instance{
		Name: name, BaseURL: "http://" + name + ":8080",
		Username: "admin", Password: "secret", Enabled: true,
	})
	if err != nil {
		t.Fatalf("creating instance: %v", err)
	}
	return in
}

func seedTorrent(t *testing.T, s *Store, instance int64, hash, name string, mutate func(*model.Torrent)) model.Torrent {
	t.Helper()
	tor := model.Torrent{
		Hash: hash, Name: name, Size: 1 << 30, Progress: 1,
		State: "stalledUP", AddedOn: time.Now().Unix() - 3600,
		Ratio: 1.5, Uploaded: 1 << 30, Downloaded: 1 << 29,
	}
	if mutate != nil {
		mutate(&tor)
	}
	if err := s.UpsertTorrents(context.Background(), instance, []model.Torrent{tor}); err != nil {
		t.Fatalf("upserting torrent: %v", err)
	}
	return tor
}

func TestInstanceCredentialsRoundTrip(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "seedbox")

	got, err := s.GetInstance(context.Background(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != "secret" {
		t.Fatalf("password did not round-trip: %q", got.Password)
	}
	if got.Undecryptable {
		t.Fatal("freshly written credential reported undecryptable")
	}
}

func TestUndecryptableCredentialIsNotFatal(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "seedbox")

	// Rotate the key underneath the row, as losing tm.db.key would.
	other, err := secret.New(secret.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	s.box = other

	got, err := s.GetInstance(context.Background(), in.ID)
	if err != nil {
		t.Fatalf("expected the instance to remain listable, got %v", err)
	}
	if !got.Undecryptable {
		t.Fatal("expected the instance to be flagged undecryptable")
	}
}

func TestQueryTorrentsFilters(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := seedInstance(t, s, "alpha")
	b := seedInstance(t, s, "beta")

	seedTorrent(t, s, a.ID, "aaa1", "Ubuntu.24.04.LTS.iso", func(x *model.Torrent) {
		x.Ratio = 0.5
		x.State = "downloading"
	})
	seedTorrent(t, s, a.ID, "bbb2", "Some.Release.2024.1080p", nil)
	seedTorrent(t, s, b.ID, "bbb2", "Some.Release.2024.1080p", nil) // cross-seed
	seedTorrent(t, s, b.ID, "ccc3", "Another.Thing.2023", func(x *model.Torrent) {
		x.Ratio = 4
	})

	cases := []struct {
		name string
		f    Filter
		want int
	}{
		{"all", Filter{}, 4},
		{"by instance", Filter{Instances: []int64{a.ID}}, 2},
		{"by state group", Filter{Groups: []string{"downloading"}}, 1},
		{"ratio below 1", Filter{RatioLT: ptr(1.0)}, 1},
		{"ratio above 2", Filter{RatioGT: ptr(2.0)}, 1},
		{"cross-seeded only", Filter{CrossSeed: ptrBool(true)}, 2},
		{"text search", Filter{Query: "ubuntu"}, 1},
		{"short text search", Filter{Query: "ub"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := s.QueryTorrents(ctx, tc.f)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != tc.want {
				t.Fatalf("got %d rows, want %d", len(page.Items), tc.want)
			}
			if page.Total != int64(tc.want) {
				t.Fatalf("total %d, want %d", page.Total, tc.want)
			}
		})
	}
}

func TestQueryTorrentsCrossSeedCount(t *testing.T) {
	s := newTestStore(t)
	a := seedInstance(t, s, "alpha")
	b := seedInstance(t, s, "beta")
	seedTorrent(t, s, a.ID, "dup", "Shared", nil)
	seedTorrent(t, s, b.ID, "dup", "Shared", nil)

	page, err := s.QueryTorrents(context.Background(), Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.CrossSeed != 2 {
			t.Fatalf("cross_seed_count = %d, want 2", item.CrossSeed)
		}
	}
}

// Keyset pagination must not repeat or skip a row, including when the
// sort column ties across many rows.
func TestKeysetPaginationCoversEveryRowOnce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	const n = 25
	for i := range n {
		seedTorrent(t, s, in.ID, hashN(i), "Same Name", func(x *model.Torrent) {
			x.Size = 1 << 20 // identical sort key on purpose
			x.AddedOn = 1000 // identical too
		})
	}

	seen := map[string]int{}
	cursor := ""
	for page := 0; page < 20; page++ {
		res, err := s.QueryTorrents(ctx, Filter{Sort: "size", Limit: 4, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range res.Items {
			seen[item.Hash]++
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(seen) != n {
		t.Fatalf("saw %d distinct rows, want %d", len(seen), n)
	}
	for hash, count := range seen {
		if count != 1 {
			t.Fatalf("row %s returned %d times", hash, count)
		}
	}
}

func TestUnknownSortIsRejected(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.QueryTorrents(context.Background(), Filter{Sort: "drop table"}); err == nil {
		t.Fatal("expected an unknown sort field to be rejected")
	}
}

func TestExistingRefsReportsMissing(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "known", "Known", nil)

	found, missing, err := s.ExistingRefs(context.Background(), []model.TorrentRef{
		{Instance: in.ID, Hash: "known"},
		{Instance: in.ID, Hash: "ghost"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || len(missing) != 1 || missing[0].Hash != "ghost" {
		t.Fatalf("found=%v missing=%v", found, missing)
	}
}

func TestAttributionPrefersWorkingAnnounce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)

	deadID, err := s.UpsertTracker(ctx, model.Tracker{Slug: "dead", Name: "Dead"})
	if err != nil {
		t.Fatal(err)
	}
	liveID, err := s.UpsertTracker(ctx, model.Tracker{Slug: "live", Name: "Live"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, deadID, "dead.example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, liveID, "live.example.org"); err != nil {
		t.Fatal(err)
	}

	ref := model.TorrentRef{Instance: in.ID, Hash: "hash1"}
	err = s.SetTorrentTrackers(ctx, ref, []model.TorrentTracker{
		{URL: "https://dead.example.org/k/announce", Host: "dead.example.org", Status: 4},
		{URL: "https://live.example.org/k/announce", Host: "live.example.org", Status: 2},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.GetTorrent(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracker == nil || got.Tracker.Slug != "live" {
		t.Fatalf("attributed to %+v, want the working announce", got.Tracker)
	}
}

// announce.example.org should resolve to a tracker known as example.org,
// and the match should be recorded so it is exact next time.
func TestAttributionMatchesRegistrableDomain(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)

	id, err := s.UpsertTracker(ctx, model.Tracker{Slug: "example", Name: "Example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, id, "example.org"); err != nil {
		t.Fatal(err)
	}

	ref := model.TorrentRef{Instance: in.ID, Hash: "hash1"}
	err = s.SetTorrentTrackers(ctx, ref, []model.TorrentTracker{
		{URL: "https://announce.example.org/k/announce", Host: "announce.example.org", Status: 2},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.GetTorrent(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tracker == nil || got.Tracker.Slug != "example" {
		t.Fatalf("attributed to %+v, want example", got.Tracker)
	}

	var bound int
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tracker_hosts WHERE host = 'announce.example.org'`).Scan(&bound)
	if err != nil {
		t.Fatal(err)
	}
	if bound != 1 {
		t.Fatal("the derived host was not recorded for next time")
	}
}

func TestUnregisteredDetection(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)

	ref := model.TorrentRef{Instance: in.ID, Hash: "hash1"}
	err := s.SetTorrentTrackers(ctx, ref, []model.TorrentTracker{
		{URL: "https://t.example.org/k/announce", Host: "t.example.org",
			Status: 4, Message: "Unregistered torrent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTorrent(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Unregistered {
		t.Fatal("expected the torrent to be flagged unregistered")
	}
}

func TestUnattributedHostsCountsTorrents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	for i := range 3 {
		seedTorrent(t, s, in.ID, hashN(i), "Release", nil)
		err := s.SetTorrentTrackers(ctx, model.TorrentRef{Instance: in.ID, Hash: hashN(i)},
			[]model.TorrentTracker{{URL: "https://nobody.example/announce", Host: "nobody.example", Status: 2}})
		if err != nil {
			t.Fatal(err)
		}
	}
	hosts, err := s.UnattributedHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].Torrents != 3 {
		t.Fatalf("got %+v, want one host with 3 torrents", hosts)
	}
}

func TestStatsOnEmptyDatabase(t *testing.T) {
	s := newTestStore(t)
	// SUM() over zero rows is NULL; the query must coalesce or this fails.
	if _, err := s.Stats(context.Background()); err != nil {
		t.Fatalf("stats on an empty database: %v", err)
	}
}

func TestFilterMatchesMirrorsSQL(t *testing.T) {
	// The SSE hub evaluates filters in memory; it must agree with the
	// database for the fields it can see.
	tor := model.Torrent{
		Instance: 1, Hash: "h", Name: "Ubuntu ISO", State: "stalledUP",
		StateGroup: "seeding", Ratio: 2, Tags: []string{"archive"},
		Tracker: &model.TrackerRef{Slug: "example"}, CrossSeed: 2,
	}
	cases := []struct {
		name string
		f    Filter
		want bool
	}{
		{"empty matches", Filter{}, true},
		{"instance match", Filter{Instances: []int64{1}}, true},
		{"instance mismatch", Filter{Instances: []int64{2}}, false},
		{"tracker match", Filter{Trackers: []string{"example"}}, true},
		{"group match", Filter{Groups: []string{"seeding"}}, true},
		{"tag match", Filter{Tags: []string{"archive"}}, true},
		{"tag mismatch", Filter{Tags: []string{"other"}}, false},
		{"ratio below", Filter{RatioLT: ptr(1.0)}, false},
		{"cross-seed", Filter{CrossSeed: ptrBool(true)}, true},
		{"query", Filter{Query: "ubuntu"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.f.Matches(tor); got != tc.want {
				t.Fatalf("Matches() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	token := []byte("token-hash")

	if err := s.CreateSession(ctx, token, -time.Hour, "agent", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TouchSession(ctx, token, time.Hour); err == nil {
		t.Fatal("expected an expired session to be rejected")
	}
	// The expired row should also be gone.
	if n, _ := s.CountSessions(ctx); n != 0 {
		t.Fatalf("expired session was not removed (%d remain)", n)
	}
}

func TestPruneRemovesOldSamples(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)

	old := time.Now().Unix() - int64((30 * 24 * time.Hour).Seconds())
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO torrent_samples (instance_id, infohash, bucket, uploaded, downloaded, ratio, up_speed)
		VALUES (?,?,?,?,?,?,?)`, in.ID, "hash1", old, 1, 1, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	pruned, err := s.Prune(ctx, 14*24*time.Hour, 365*24*time.Hour, 365*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if pruned["torrent_samples"] == 0 {
		t.Fatal("expected the old sample to be pruned")
	}
}

func TestHostHelpers(t *testing.T) {
	cases := []struct{ in, wantHost, wantDomain string }{
		{"https://announce.example.org:2053/abc123/announce", "announce.example.org", "example.org"},
		{"http://tracker.example.co.uk/announce", "tracker.example.co.uk", "example.co.uk"},
		{"udp://open.tracker.example:1337/announce", "open.tracker.example", "tracker.example"},
	}
	for _, tc := range cases {
		if got := HostFromAnnounce(tc.in); got != tc.wantHost {
			t.Errorf("HostFromAnnounce(%q) = %q, want %q", tc.in, got, tc.wantHost)
		}
		if got := RegistrableDomain(tc.wantHost); got != tc.wantDomain {
			t.Errorf("RegistrableDomain(%q) = %q, want %q", tc.wantHost, got, tc.wantDomain)
		}
	}
}

func TestIsUnregistered(t *testing.T) {
	yes := []string{
		"Unregistered torrent", "torrent not registered with this tracker",
		"Torrent not found", "unknown torrent",
	}
	no := []string{"", "Announce OK", "too many requests", "tracker is down"}
	for _, m := range yes {
		if !IsUnregistered(m) {
			t.Errorf("IsUnregistered(%q) = false, want true", m)
		}
	}
	for _, m := range no {
		if IsUnregistered(m) {
			t.Errorf("IsUnregistered(%q) = true, want false", m)
		}
	}
}

func ptr(f float64) *float64 { return &f }
func ptrBool(b bool) *bool   { return &b }

func hashN(i int) string {
	const hex = "0123456789abcdef"
	return string([]byte{hex[i%16], hex[(i/16)%16], hex[(i/256)%16]}) + "0000"
}

// Prowlarr can list the same category id twice in one indexer's tree; a
// sync must not fail on it.
func TestReplaceCategoriesToleratesDuplicateIDs(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	id, err := s.UpsertTracker(ctx, model.Tracker{Slug: "seedpool", Name: "Seedpool"})
	if err != nil {
		t.Fatal(err)
	}
	cats := []model.Category{
		{ID: 100006, Newznab: 2000, Name: "Movies", Parent: 0},
		{ID: 100006, Newznab: 5000, Name: "Movies (again)", Parent: 5000},
		{ID: 2040, Newznab: 2000, Name: "Movies/HD", Parent: 2000},
	}
	if err := s.ReplaceCategories(ctx, id, cats); err != nil {
		t.Fatalf("duplicate category id was rejected: %v", err)
	}

	got, err := s.Categories(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("stored %d categories, want 2 after deduplication: %+v", len(got), got)
	}
	for _, c := range got {
		if c.ID == 100006 && c.Name != "Movies" {
			t.Fatalf("the first occurrence should win, got %q", c.Name)
		}
	}

	// A re-sync must stay idempotent.
	if err := s.ReplaceCategories(ctx, id, cats); err != nil {
		t.Fatalf("re-sync failed: %v", err)
	}
}

func TestDuplicateInstanceNameIsReportedClearly(t *testing.T) {
	s := newTestStore(t)
	seedInstance(t, s, "seedbox")

	_, err := s.CreateInstance(context.Background(), model.Instance{
		Name: "seedbox", BaseURL: "http://other:8080", Username: "u", Password: "p",
	})
	if !errors.Is(err, ErrDuplicate) {
		t.Fatalf("err = %v, want ErrDuplicate", err)
	}
	if strings.Contains(err.Error(), "UNIQUE constraint") {
		t.Fatalf("the raw SQLite message leaked: %v", err)
	}
}

func TestTrackerUsageGroupsCategoriesAndTags(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	id, err := s.UpsertTracker(ctx, model.Tracker{Slug: "astra", Name: "AstraTorrent"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, id, "astra.example"); err != nil {
		t.Fatal(err)
	}

	// Two categories, overlapping tags, and one torrent with no category.
	rows := []struct {
		hash, category string
		tags           []string
		size           int64
	}{
		{"h1", "movies", []string{"archive", "4k"}, 10},
		{"h2", "movies", []string{"archive"}, 20},
		{"h3", "movies", nil, 30},
		{"h4", "tv", []string{"seasonal"}, 40},
		{"h5", "", []string{"archive"}, 50},
	}
	for _, r := range rows {
		seedTorrent(t, s, in.ID, r.hash, "Release "+r.hash, func(x *model.Torrent) {
			x.Category = r.category
			x.Tags = r.tags
			x.Size = r.size
		})
		err := s.SetTorrentTrackers(ctx, model.TorrentRef{Instance: in.ID, Hash: r.hash},
			[]model.TorrentTracker{{URL: "https://astra.example/k/announce", Host: "astra.example", Status: 2}})
		if err != nil {
			t.Fatal(err)
		}
	}

	usage, err := s.TrackerUsage(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 3 {
		t.Fatalf("got %d categories, want 3: %+v", len(usage), usage)
	}
	// Busiest category first.
	if usage[0].Category != "movies" || usage[0].Torrents != 3 {
		t.Fatalf("first category = %+v, want movies with 3", usage[0])
	}
	if usage[0].SizeBytes != 60 {
		t.Fatalf("movies size = %d, want 60", usage[0].SizeBytes)
	}

	tags := map[string]int64{}
	for _, tag := range usage[0].Tags {
		tags[tag.Tag] = tag.Torrents
	}
	if tags["archive"] != 2 || tags["4k"] != 1 {
		t.Fatalf("movies tags = %+v, want archive 2 and 4k 1", usage[0].Tags)
	}
	// Busiest tag first within a category.
	if usage[0].Tags[0].Tag != "archive" {
		t.Fatalf("tags are not ordered by count: %+v", usage[0].Tags)
	}

	// The uncategorised bucket is reported, not dropped.
	var uncategorised bool
	for _, u := range usage {
		if u.Category == "" {
			uncategorised = true
			if u.Torrents != 1 {
				t.Fatalf("uncategorised = %+v, want 1 torrent", u)
			}
		}
	}
	if !uncategorised {
		t.Fatal("torrents with no category were dropped")
	}
}

func TestTrackerUsageIgnoresOtherTrackers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	mine, err := s.UpsertTracker(ctx, model.Tracker{Slug: "mine", Name: "Mine"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, mine, "mine.example"); err != nil {
		t.Fatal(err)
	}
	other, err := s.UpsertTracker(ctx, model.Tracker{Slug: "other", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTrackerHost(ctx, other, "other.example"); err != nil {
		t.Fatal(err)
	}

	for hash, host := range map[string]string{"h1": "mine.example", "h2": "other.example"} {
		seedTorrent(t, s, in.ID, hash, "Release", func(x *model.Torrent) { x.Category = "movies" })
		err := s.SetTorrentTrackers(ctx, model.TorrentRef{Instance: in.ID, Hash: hash},
			[]model.TorrentTracker{{URL: "https://" + host + "/k/announce", Host: host, Status: 2}})
		if err != nil {
			t.Fatal(err)
		}
	}

	usage, err := s.TrackerUsage(ctx, mine)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Torrents != 1 {
		t.Fatalf("usage = %+v, want only this tracker's single torrent", usage)
	}
}

func TestAuditSummaryCounts(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	entries := []model.AuditEntry{
		{Actor: "ui", Action: "start", Outcome: "ok"},
		{Actor: "ui", Action: "start", Outcome: "ok"},
		{Actor: "cli", Action: "delete", Outcome: "partial"},
		{Actor: "ui", Action: "delete", Outcome: "error"},
	}
	for _, e := range entries {
		if err := s.WriteAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// One entry outside the window.
	old := model.AuditEntry{Actor: "ui", Action: "stop", Outcome: "ok", At: time.Now().Unix() - 86400}
	if err := s.WriteAudit(ctx, old); err != nil {
		t.Fatal(err)
	}

	sum, err := s.AuditSummary(ctx, time.Now().Unix()-3600)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 4 {
		t.Fatalf("total = %d, want 4 (the older entry is outside the window)", sum.Total)
	}
	if sum.Outcome["ok"] != 2 || sum.Outcome["partial"] != 1 || sum.Outcome["error"] != 1 {
		t.Fatalf("by outcome = %+v", sum.Outcome)
	}
	if sum.Action["start"] != 2 || sum.Action["delete"] != 2 {
		t.Fatalf("by action = %+v", sum.Action)
	}
}

func TestHourlyTotalsAggregatesAcrossInstances(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := seedInstance(t, s, "alpha")
	b := seedInstance(t, s, "beta")

	hour := (time.Now().Unix() / 3600) * 3600
	for i, in := range []model.Instance{a, b} {
		for h := 0; h < 2; h++ {
			_, err := s.db.ExecContext(ctx, `
				INSERT INTO rollup_hourly (scope, scope_id, hour, torrents, size, uploaded, downloaded)
				VALUES ('instance', ?, ?, ?, ?, ?, ?)`,
				in.ID, hour-int64(h)*3600, 1, 100, int64(1000*(i+1)+h), 0)
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	points, err := s.HourlyTotals(ctx, "instance", hour-7200)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 {
		t.Fatalf("got %d hours, want 2: %+v", len(points), points)
	}
	// Both instances' figures are summed per hour.
	if points[1].Uploaded != 1000+2000 {
		t.Fatalf("latest hour uploaded = %d, want 3000", points[1].Uploaded)
	}
	// Ascending by hour, so a caller can difference consecutive points.
	if points[0].Hour >= points[1].Hour {
		t.Fatal("points are not in ascending hour order")
	}
}
