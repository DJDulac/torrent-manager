package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/store"
)

// fakeProwlarr serves the indexer list the tests need.
type fakeProwlarr struct {
	*httptest.Server
	indexers []map[string]any
}

func newFakeProwlarr(t *testing.T, indexers ...map[string]any) *fakeProwlarr {
	t.Helper()
	f := &fakeProwlarr{indexers: indexers}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v1/indexer", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.indexers)
	})

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// indexer builds one Prowlarr indexer entry.
func indexer(id int64, name, definition, host string, cats ...map[string]any) map[string]any {
	if cats == nil {
		cats = []map[string]any{}
	}
	entry := map[string]any{
		"id":             id,
		"name":           name,
		"definitionName": definition,
		"protocol":       "torrent",
		"enable":         true,
		"capabilities":   map[string]any{"categories": cats},
	}
	if host != "" {
		entry["indexerUrls"] = []string{"https://" + host + "/"}
		entry["fields"] = []map[string]any{{"name": "baseUrl", "value": "https://" + host + "/"}}
	}
	return entry
}

func category(id int64, name string, subs ...map[string]any) map[string]any {
	if subs == nil {
		subs = []map[string]any{}
	}
	return map[string]any{"id": id, "name": name, "subCategories": subs}
}

func newTestService(t *testing.T, f *fakeProwlarr) (*Service, *store.Store) {
	t.Helper()
	box, err := secret.New(secret.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(t.TempDir(), "tm.db"), Log: zerolog.Nop(), Box: box,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	err = st.SetProwlarr(context.Background(), store.ProwlarrConfig{
		BaseURL: f.URL, APIKey: "test-key", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, zerolog.Nop()), st
}

func slugs(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	list, err := st.ListTrackers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, k := range list {
		out[k.Slug] = k.Name
	}
	return out
}

// The regression this whole file exists for: one indexer that cannot be
// saved used to abort the loop, so every indexer Prowlarr listed after it
// silently never synced. It looks exactly like "that one tracker never
// syncs" — for every tracker after the broken one.
func TestSyncContinuesAfterAFailingIndexer(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(1, "Alpha", "Alpha", "alpha.example"),
		// No name at all, so no key can be derived from it.
		indexer(2, "", "", "broken.example"),
		indexer(3, "AstraTorrent", "AstraTorrent", "astratorrent.example"),
	)
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatalf("a single bad indexer must not fail the sync: %v", err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("failed = %+v, want exactly one", res.Failed)
	}
	if res.Indexers != 3 || res.Trackers != 2 {
		t.Fatalf("indexers = %d, trackers = %d; want 3 seen and 2 saved", res.Indexers, res.Trackers)
	}

	got := slugs(t, st)
	// The one listed *after* the failure is the one that used to vanish.
	if _, ok := got["astratorrent"]; !ok {
		t.Fatalf("the indexer after the failure did not sync: %v", got)
	}
	if _, ok := got["alpha"]; !ok {
		t.Fatalf("the indexer before the failure did not sync: %v", got)
	}
}

// A partly failed run must not leave Settings showing a clean "last
// synced": the operator would have no reason to look.
func TestPartialSyncIsRecorded(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(1, "Alpha", "Alpha", "alpha.example"),
		indexer(2, "", "", "broken.example"),
	)
	svc, st := newTestService(t, f)

	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.GetProwlarr(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LastError == "" {
		t.Fatal("a partial sync recorded no error")
	}
	if cfg.LastSyncAt != 0 {
		t.Fatal("a partial sync should not stamp a successful sync time")
	}
}

func TestCleanSyncClearsTheError(t *testing.T) {
	f := newFakeProwlarr(t, indexer(1, "Alpha", "Alpha", "alpha.example"))
	svc, st := newTestService(t, f)

	if _, err := svc.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.GetProwlarr(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LastError != "" {
		t.Fatalf("last_error = %q, want empty", cfg.LastError)
	}
	if cfg.LastSyncAt == 0 {
		t.Fatal("a clean sync did not stamp a sync time")
	}
}

// Two Prowlarr entries for the same tracker share a definition name, and
// so a slug. Merging them into one row would lose whichever synced first.
func TestSyncDisambiguatesSlugCollisions(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(7, "Astra", "AstraTorrent", "astratorrent.example"),
		indexer(9, "Astra (API)", "AstraTorrent", "api.astratorrent.example"),
	)
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Trackers != 2 {
		t.Fatalf("trackers = %d, want both stored", res.Trackers)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("the collision was not reported")
	}

	got := slugs(t, st)
	// The lower Prowlarr id keeps the plain slug, so an attached policy
	// stays attached.
	if got["astratorrent"] != "Astra" {
		t.Fatalf("the lower id did not keep the plain slug: %v", got)
	}
	if _, ok := got["astratorrent-9"]; !ok {
		t.Fatalf("the colliding indexer got no key of its own: %v", got)
	}
}

// A host belongs to one tracker. Letting each sync reassign it would flip
// thousands of torrents' attribution back and forth.
func TestSyncKeepsTheFirstClaimOnAHostConflict(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(4, "Second", "Second", "shared.example"),
		indexer(2, "First", "First", "shared.example"),
	)
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("the host conflict was not reported")
	}

	list, err := st.ListTrackers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, k := range list {
		for _, h := range k.Hosts {
			if h == "shared.example" {
				owners++
				// Processing is ordered by Prowlarr id, so the lower one wins.
				if k.Slug != "first" {
					t.Fatalf("host went to %q, want the lower Prowlarr id", k.Slug)
				}
			}
		}
	}
	if owners != 1 {
		t.Fatalf("%d trackers claim the host, want 1", owners)
	}
}

// Ordering must not depend on Prowlarr's response order, or the winner of
// a conflict changes from run to run.
func TestSyncOrderIsStable(t *testing.T) {
	forward := newFakeProwlarr(t,
		indexer(2, "First", "First", "shared.example"),
		indexer(4, "Second", "Second", "shared.example"),
	)
	reversed := newFakeProwlarr(t,
		indexer(4, "Second", "Second", "shared.example"),
		indexer(2, "First", "First", "shared.example"),
	)

	winner := func(f *fakeProwlarr) string {
		svc, st := newTestService(t, f)
		if _, err := svc.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		list, err := st.ListTrackers(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range list {
			for _, h := range k.Hosts {
				if h == "shared.example" {
					return k.Slug
				}
			}
		}
		return ""
	}
	if a, b := winner(forward), winner(reversed); a != b {
		t.Fatalf("host owner depends on response order: %q vs %q", a, b)
	}
}

func TestSyncSkipsUsenetIndexers(t *testing.T) {
	news := indexer(2, "Newsy", "Newsy", "news.example")
	news["protocol"] = "usenet"

	f := newFakeProwlarr(t, indexer(1, "Alpha", "Alpha", "alpha.example"), news)
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Indexers != 1 {
		t.Fatalf("skipped = %d, indexers = %d", res.Skipped, res.Indexers)
	}
	if _, ok := slugs(t, st)["newsy"]; ok {
		t.Fatal("a usenet indexer was stored")
	}
}

func TestSyncStoresNestedCategories(t *testing.T) {
	f := newFakeProwlarr(t, indexer(1, "Astra", "AstraTorrent", "astratorrent.example",
		category(2000, "Movies", category(2040, "Movies/HD"), category(2045, "Movies/Remux")),
		category(5000, "TV", category(5030, "TV/SD")),
	))
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Categories != 5 {
		t.Fatalf("categories = %d, want 5 flattened", res.Categories)
	}

	k, err := st.GetTracker(context.Background(), "astratorrent")
	if err != nil {
		t.Fatal(err)
	}
	cats, err := st.Categories(context.Background(), k.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cats {
		if c.ID == 2040 && c.Newznab != 2000 {
			t.Fatalf("subcategory 2040 normalised to %d, want 2000", c.Newznab)
		}
	}
}

// Prowlarr can list the same category id twice in one tree; that used to
// abort the indexer, and with it every indexer after it.
func TestSyncToleratesDuplicateCategoryIDs(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(1, "Seedpool", "Seedpool (API)", "seedpool.example",
			category(100006, "Movies"),
			category(100006, "Movies again"),
		),
		indexer(2, "AstraTorrent", "AstraTorrent", "astratorrent.example"),
	)
	svc, st := newTestService(t, f)

	res, err := svc.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ok() {
		t.Fatalf("duplicate category ids failed the sync: %+v", res.Failed)
	}
	if _, ok := slugs(t, st)["astratorrent"]; !ok {
		t.Fatal("the indexer after the duplicate did not sync")
	}
}

func TestSyncIsIdempotent(t *testing.T) {
	f := newFakeProwlarr(t,
		indexer(1, "Alpha", "Alpha", "alpha.example", category(2000, "Movies")),
		indexer(2, "AstraTorrent", "AstraTorrent", "astratorrent.example", category(5000, "TV")),
	)
	svc, st := newTestService(t, f)
	ctx := context.Background()

	first, err := svc.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.Trackers != first.Trackers || second.Categories != first.Categories {
		t.Fatalf("second run differs: %+v vs %+v", second, first)
	}
	if !second.Ok() || len(second.Warnings) != 0 {
		t.Fatalf("second run reported problems: %+v", second)
	}
	if n := len(slugs(t, st)); n != 2 {
		t.Fatalf("%d trackers stored after two runs, want 2", n)
	}
}

func TestSyncWithoutProwlarrIsNotConfigured(t *testing.T) {
	box, err := secret.New(secret.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(t.TempDir(), "tm.db"), Log: zerolog.Nop(), Box: box,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = New(st, zerolog.Nop()).Sync(context.Background())
	if err != ErrNotConfigured {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestSyncReportsAnUnreachableProwlarr(t *testing.T) {
	f := newFakeProwlarr(t)
	svc, st := newTestService(t, f)
	f.Close() // Prowlarr goes away

	if _, err := svc.Sync(context.Background()); err == nil {
		t.Fatal("expected an unreachable Prowlarr to be an error")
	}
	cfg, err := st.GetProwlarr(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.LastError, "prowlarr") && cfg.LastError == "" {
		t.Fatalf("last_error = %q, want the transport failure", cfg.LastError)
	}
}
