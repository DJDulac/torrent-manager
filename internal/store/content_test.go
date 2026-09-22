package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
)

// seedContent records an identity for a hash.
func seedContent(t *testing.T, s *Store, hash, layout, digest string, mutate func(*model.Content)) model.Content {
	t.Helper()
	c := model.Content{
		InfoHash: hash, Status: model.ContentOK, Algo: 1,
		LayoutKey: layout, LooseKey: "loose-" + layout, PieceDigest: digest,
		PieceLength: 1 << 24, FileCount: 2, ContentSize: 1 << 30,
		ScannedAt: time.Now().Unix(),
	}
	if mutate != nil {
		mutate(&c)
	}
	if err := s.SaveContent(context.Background(), c); err != nil {
		t.Fatalf("seeding content: %v", err)
	}
	return c
}

// attributed seeds a torrent and points it at a tracker, which is what
// makes it count towards "which trackers hold this".
func attributed(t *testing.T, s *Store, instance int64, hash, name, trackerSlug string) {
	t.Helper()
	ctx := context.Background()
	seedTorrent(t, s, instance, hash, name, nil)

	if trackerSlug == "" {
		return
	}
	id, err := s.UpsertTracker(ctx, model.Tracker{Slug: trackerSlug, Name: trackerSlug})
	if err != nil {
		t.Fatal(err)
	}
	host := trackerSlug + ".example"
	if err := s.AddTrackerHost(ctx, id, host); err != nil {
		t.Fatal(err)
	}
	err = s.SetTorrentTrackers(ctx, model.TorrentRef{Instance: instance, Hash: hash},
		[]model.TorrentTracker{{URL: "https://" + host + "/k/announce", Host: host, Status: 2}})
	if err != nil {
		t.Fatal(err)
	}
}

// The same infohash on two instances is one piece of content held twice,
// not two pieces. Getting this backwards would double every count.
func TestGroupCountsHashesSeparatelyFromMembers(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := seedInstance(t, s, "alpha")
	b := seedInstance(t, s, "beta")

	// One hash on two instances, plus a second hash of the same content.
	attributed(t, s, a.ID, "hash1", "Release", "alpha-tracker")
	attributed(t, s, b.ID, "hash1", "Release", "alpha-tracker")
	attributed(t, s, a.ID, "hash2", "Release", "beta-tracker")
	seedContent(t, s, "hash1", "layoutA", "digestA", nil)
	seedContent(t, s, "hash2", "layoutA", "digestA", nil)

	page, err := s.ContentGroups(ctx, GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("got %d groups, want 1: %+v", len(page.Items), page.Items)
	}
	g := page.Items[0]
	if g.Members != 3 {
		t.Fatalf("members = %d, want 3 (instance,hash) pairs", g.Members)
	}
	if g.Hashes != 2 {
		t.Fatalf("hashes = %d, want 2 distinct infohashes", g.Hashes)
	}
}

// Content on a single torrent is not yet a group worth listing.
func TestGroupsNeedTwoHashesByDefault(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "alpha")
	attributed(t, s, in.ID, "lonely", "Release", "alpha-tracker")
	seedContent(t, s, "lonely", "layoutA", "digestA", nil)

	page, err := s.ContentGroups(context.Background(), GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("a single-torrent group was listed: %+v", page.Items)
	}

	page, err = s.ContentGroups(context.Background(), GroupFilter{MinHashes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("min_hashes=1 did not list it: %+v", page.Items)
	}
}

func TestGroupsExcludeUnscannedAndUnsupported(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "scanned1", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "scanned2", "Release", "beta-tracker")
	attributed(t, s, in.ID, "unscanned", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "broken", "Release", "alpha-tracker")

	seedContent(t, s, "scanned1", "layoutA", "digestA", nil)
	seedContent(t, s, "scanned2", "layoutA", "digestA", nil)
	seedContent(t, s, "broken", "", "", func(c *model.Content) {
		c.Status = model.ContentUnsupported
		c.LastError = "no usable file list"
	})

	page, err := s.ContentGroups(context.Background(), GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Hashes != 2 {
		t.Fatalf("groups = %+v", page.Items)
	}
}

// Verification is pairwise. One shared digest across the group proves every
// member identical; a member alone in its variant is unproven, not
// different.
func TestVerificationIsPairwise(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "same1", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "same2", "Release", "beta-tracker")
	attributed(t, s, in.ID, "other", "Release", "gamma-tracker")
	seedContent(t, s, "same1", "layoutA", "digestA", nil)
	seedContent(t, s, "same2", "layoutA", "digestA", nil)
	seedContent(t, s, "other", "layoutA", "digestB", func(c *model.Content) {
		c.PieceLength = 1 << 23 // a different piece length is why it cannot be proven
	})

	group, err := s.ContentGroup(ctx, "layoutA")
	if err != nil {
		t.Fatal(err)
	}
	if group.Variants != 2 {
		t.Fatalf("variants = %d, want 2", group.Variants)
	}
	if group.Verified {
		t.Fatal("a group with two variants must not claim to be verified")
	}

	byHash := map[string]model.ContentMember{}
	for _, m := range group.Torrents {
		byHash[m.Hash] = m
	}
	if !byHash["same1"].Verified || !byHash["same2"].Verified {
		t.Fatal("members sharing a digest must be verified against each other")
	}
	if byHash["other"].Verified {
		t.Fatal("a member alone in its variant cannot be verified")
	}
	if byHash["same1"].Variant == byHash["other"].Variant {
		t.Fatal("different digests must land in different variants")
	}
}

func TestFullyVerifiedGroup(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "a", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "b", "Release", "beta-tracker")
	seedContent(t, s, "a", "layoutA", "digestA", nil)
	seedContent(t, s, "b", "layoutA", "digestA", nil)

	page, err := s.ContentGroups(context.Background(), GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Items[0].Verified {
		t.Fatal("one shared digest across every member should be verified")
	}
}

// The denominator for "missing from" is trackers you have a relationship
// with — not every tracker Prowlarr ever told us about.
func TestUploadTargetsDenominator(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	// A tracker we hold a torrent on.
	attributed(t, s, in.ID, "held", "Release", "held-tracker")

	// A tracker we only declared a policy for.
	policyID, err := s.UpsertTracker(ctx, model.Tracker{Slug: "policy-tracker", Name: "Policy"})
	if err != nil {
		t.Fatal(err)
	}
	ratio := 1.0
	if err := s.SetPolicy(ctx, policyID, model.Policy{MinRatio: &ratio}); err != nil {
		t.Fatal(err)
	}

	// A tracker from a Prowlarr sync that we have nothing to do with.
	if _, err := s.UpsertTracker(ctx, model.Tracker{
		Slug: "stranger", Name: "Stranger", ProwlarrSynced: true,
	}); err != nil {
		t.Fatal(err)
	}

	targets, err := s.UploadTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slugs := map[string]bool{}
	for _, tr := range targets {
		slugs[tr.Slug] = true
	}
	if !slugs["held-tracker"] || !slugs["policy-tracker"] {
		t.Fatalf("targets = %+v, want the held and the policy tracker", targets)
	}
	if slugs["stranger"] {
		t.Fatal("a tracker we have no relationship with is in the denominator")
	}
}

func TestMissingFromUsesTheDenominator(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "a", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "b", "Release", "beta-tracker")
	// A third tracker we hold something else on, so it is a target but is
	// missing this content.
	attributed(t, s, in.ID, "elsewhere", "Other", "gamma-tracker")

	seedContent(t, s, "a", "layoutA", "digestA", nil)
	seedContent(t, s, "b", "layoutA", "digestA", nil)

	page, err := s.ContentGroups(ctx, GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	g := page.Items[0]

	on := map[string]bool{}
	for _, tr := range g.On {
		on[tr.Slug] = true
	}
	missing := map[string]bool{}
	for _, tr := range g.MissingFrom {
		missing[tr.Slug] = true
	}
	if !on["alpha-tracker"] || !on["beta-tracker"] {
		t.Fatalf("on = %+v", g.On)
	}
	if !missing["gamma-tracker"] {
		t.Fatalf("missing = %+v, want gamma-tracker", g.MissingFrom)
	}
	if missing["alpha-tracker"] {
		t.Fatal("a tracker that holds the content was reported missing")
	}

	filtered, err := s.ContentGroups(ctx, GroupFilter{MissingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Items) != 1 {
		t.Fatalf("missing-only = %+v", filtered.Items)
	}
}

// A member whose announce list has never been fetched contributes no
// tracker, so the group would look falsely missing from everything. The
// count is what lets the UI say "attribution pending" instead.
func TestUnattributedMembersAreCounted(t *testing.T) {
	s := newTestStore(t)
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "known", "Release", "alpha-tracker")
	seedTorrent(t, s, in.ID, "unknown", "Release", nil) // never attributed
	seedContent(t, s, "known", "layoutA", "digestA", nil)
	seedContent(t, s, "unknown", "layoutA", "digestA", nil)

	page, err := s.ContentGroups(context.Background(), GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	g := page.Items[0]
	if g.Unattributed != 1 {
		t.Fatalf("unattributed = %d, want 1", g.Unattributed)
	}
	if !g.AttributionPending() {
		t.Fatal("the group should report attribution as pending")
	}
}

// Keyset pages must neither repeat nor skip, including when every sort key
// ties — the same trick TestKeysetPaginationCoversEveryRowOnce uses.
func TestGroupKeysetCoversEveryGroupOnce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	const groups = 25
	for i := range groups {
		layout := fmt.Sprintf("layout%02d", i)
		for j := range 2 {
			hash := fmt.Sprintf("h%02d%d", i, j)
			attributed(t, s, in.ID, hash, "Release", fmt.Sprintf("tracker%d", j))
			seedContent(t, s, hash, layout, "digest", func(c *model.Content) {
				c.ContentSize = 1 << 30 // identical on purpose
			})
		}
	}

	seen := map[string]int{}
	cursor := ""
	for page := 0; page < 20; page++ {
		res, err := s.ContentGroups(ctx, GroupFilter{Limit: 4, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range res.Items {
			seen[g.Key]++
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	if len(seen) != groups {
		t.Fatalf("saw %d distinct groups, want %d", len(seen), groups)
	}
	for key, n := range seen {
		if n != 1 {
			t.Fatalf("group %s returned %d times", key, n)
		}
	}
}

// Near misses: the same shape, a different layout. This is the "minor
// difference" the operator has to see rather than be told about.
func TestRelatedSurfacesNearMisses(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	attributed(t, s, in.ID, "a", "Release", "alpha-tracker")
	attributed(t, s, in.ID, "b", "Release", "beta-tracker")
	attributed(t, s, in.ID, "nearly", "Release with an extra file", "gamma-tracker")

	seedContent(t, s, "a", "layoutA", "digestA", nil)
	seedContent(t, s, "b", "layoutA", "digestA", nil)
	// Same loose key (same shape), different layout.
	seedContent(t, s, "nearly", "layoutB", "digestC", func(c *model.Content) {
		c.LooseKey = "loose-layoutA"
	})

	group, err := s.ContentGroup(ctx, "layoutA")
	if err != nil {
		t.Fatal(err)
	}
	if len(group.Related) != 1 || group.Related[0].Hash != "nearly" {
		t.Fatalf("related = %+v, want the near miss", group.Related)
	}
	for _, m := range group.Torrents {
		if m.Hash == "nearly" {
			t.Fatal("a near miss must not be a member")
		}
	}
}

func TestContentGroupUnknownKey(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.ContentGroup(context.Background(), "nope"); err != ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// ── The scan ─────────────────────────────────────────────────────────────

func TestNextScanBatchWalksForwardAndResumes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	for i := range 5 {
		seedTorrent(t, s, in.ID, fmt.Sprintf("h%d", i), "Release", nil)
	}

	first, cursor, err := s.NextScanBatch(ctx, "", 1, 6, time.Now().Unix(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 {
		t.Fatalf("got %d candidates, want 2", len(first))
	}
	if cursor != first[1].Hash {
		t.Fatalf("cursor = %q, want the last hash seen", cursor)
	}

	// A fresh call from the cursor must not repeat what it already handed
	// out — this is what makes a restart resume rather than start over.
	second, _, err := s.NextScanBatch(ctx, cursor, 1, 6, time.Now().Unix(), 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range first {
		for _, b := range second {
			if a.Hash == b.Hash {
				t.Fatalf("hash %s handed out twice", a.Hash)
			}
		}
	}
}

// One hash on two instances is one unit of work: the infohash is what the
// identity is a property of.
func TestNextScanBatchDeduplicatesAcrossInstances(t *testing.T) {
	s := newTestStore(t)
	a := seedInstance(t, s, "alpha")
	b := seedInstance(t, s, "beta")
	seedTorrent(t, s, a.ID, "shared", "Release", nil)
	seedTorrent(t, s, b.ID, "shared", "Release", nil)

	got, _, err := s.NextScanBatch(context.Background(), "", 1, 6, time.Now().Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d candidates for one hash on two instances, want 1", len(got))
	}
}

func TestNextScanBatchSkipsScannedAndHonoursAlgo(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "done", "Release", nil)
	seedTorrent(t, s, in.ID, "stale", "Release", nil)

	seedContent(t, s, "done", "layoutA", "digestA", func(c *model.Content) { c.Algo = 1 })
	seedContent(t, s, "stale", "layoutB", "digestB", func(c *model.Content) { c.Algo = 0 })

	got, _, err := s.NextScanBatch(ctx, "", 1, 6, time.Now().Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Hash != "stale" {
		t.Fatalf("got %+v, want only the row from an older algorithm", got)
	}
}

func TestRetryRowsWaitForTheirBackoff(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "flaky", "Release", nil)

	seedContent(t, s, "flaky", "", "", func(c *model.Content) {
		c.Status = model.ContentRetry
		c.Attempts = 1
		c.LastError = "connection refused"
	})

	// Immediately after the failure the row is not due.
	got, _, err := s.NextScanBatch(ctx, "", 1, 6, time.Now().Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a just-failed row was retried immediately: %+v", got)
	}

	// Well past the backoff it is.
	got, _, err = s.NextScanBatch(ctx, "", 1, 6, time.Now().Add(48*time.Hour).Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("the row never came back: %+v", got)
	}

	// Past max_attempts it is given up on.
	seedContent(t, s, "flaky", "", "", func(c *model.Content) {
		c.Status = model.ContentRetry
		c.Attempts = 6
	})
	got, _, err = s.NextScanBatch(ctx, "", 1, 6, time.Now().Add(48*time.Hour).Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a row past max_attempts was retried: %+v", got)
	}
}

// The identity is keyed by infohash so it outlives the mirror. A full
// resync is pure upserts and must not cost a single re-export.
func TestFullResyncDoesNotInvalidateContent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)
	seedContent(t, s, "hash1", "layoutA", "digestA", nil)

	// Re-upsert every row, as a full_update does.
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)

	got, _, err := s.NextScanBatch(ctx, "", 1, 6, time.Now().Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a resync put %d scanned torrents back in the queue", len(got))
	}
}

// Removing and re-adding a torrent must not cost a re-export either.
func TestContentSurvivesTorrentDeletion(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "hash1", "Release", nil)
	seedContent(t, s, "hash1", "layoutA", "digestA", nil)

	if err := s.DeleteTorrents(ctx, in.ID, []string{"hash1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ContentFor(ctx, "hash1"); err != nil {
		t.Fatalf("the identity did not survive the torrent: %v", err)
	}

	seedTorrent(t, s, in.ID, "hash1", "Release", nil)
	got, _, err := s.NextScanBatch(ctx, "", 1, 6, time.Now().Unix(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("re-adding a torrent cost a re-export")
	}
}

func TestPruneCollectsOrphanContent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")
	seedTorrent(t, s, in.ID, "kept", "Release", nil)
	seedContent(t, s, "kept", "layoutA", "digestA", nil)
	seedContent(t, s, "orphan", "layoutB", "digestB", nil)

	pruned, err := s.Prune(ctx, time.Hour, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if pruned["torrent_content"] != 1 {
		t.Fatalf("pruned %d orphans, want 1", pruned["torrent_content"])
	}
	if _, err := s.ContentFor(ctx, "kept"); err != nil {
		t.Fatal("the prune removed a live identity")
	}
}

func TestScanPauseIsPersisted(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	state, err := s.ScanState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Paused {
		t.Fatal("a fresh database should not be paused")
	}
	if err := s.SetScanPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	state, err = s.ScanState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Paused {
		t.Fatal("pause was not persisted")
	}
}

func TestScanProgressAndCursor(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	for i := range 4 {
		seedTorrent(t, s, in.ID, fmt.Sprintf("h%d", i), "Release", nil)
	}
	seedContent(t, s, "h0", "layoutA", "digestA", nil)
	seedContent(t, s, "h1", "layoutA", "digestA", nil)
	seedContent(t, s, "h2", "", "", func(c *model.Content) {
		c.Status = model.ContentUnsupported
	})

	if err := s.SaveScanProgress(ctx, "h2", 1, time.Now().Unix(), 3); err != nil {
		t.Fatal(err)
	}

	progress, err := s.ScanProgress(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if progress.Hashes != 4 {
		t.Fatalf("hashes = %d, want 4", progress.Hashes)
	}
	if progress.Scanned != 2 || progress.Unsupported != 1 {
		t.Fatalf("scanned = %d, unsupported = %d", progress.Scanned, progress.Unsupported)
	}
	if progress.Pending != 1 {
		t.Fatalf("pending = %d, want 1", progress.Pending)
	}
	if progress.Groups != 1 {
		t.Fatalf("groups = %d, want 1", progress.Groups)
	}
	if progress.Cursor != "h2" || progress.Sweep != 1 || progress.ScannedTotal != 3 {
		t.Fatalf("state = %+v", progress.ScanState)
	}
	if progress.Done() {
		t.Fatal("a pending torrent should not report done")
	}
}

// The content_key filter has to work through the whole chain, including
// the in-memory twin the SSE hub uses.
func TestContentKeyFilter(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	in := seedInstance(t, s, "alpha")

	seedTorrent(t, s, in.ID, "a", "Release A", nil)
	seedTorrent(t, s, in.ID, "b", "Release B", nil)
	seedContent(t, s, "a", "layoutA", "digestA", nil)
	seedContent(t, s, "b", "layoutB", "digestB", nil)

	page, err := s.QueryTorrents(ctx, Filter{ContentKey: "layoutA"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Hash != "a" {
		t.Fatalf("items = %+v", page.Items)
	}
	if page.Total != 1 {
		t.Fatalf("total = %d, want the count query to agree with the page", page.Total)
	}
	if page.Items[0].ContentKey != "layoutA" {
		t.Fatalf("content key did not reach the model: %+v", page.Items[0])
	}

	// The in-memory twin must agree.
	f := Filter{ContentKey: "layoutA"}
	if !f.Matches(page.Items[0]) {
		t.Fatal("Matches rejected a row the SQL returned")
	}
	if f.Matches(model.Torrent{ContentKey: "layoutB"}) {
		t.Fatal("Matches accepted a row from another group")
	}
}
