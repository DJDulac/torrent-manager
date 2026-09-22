package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

// fakeQbit serves just enough of the qBittorrent API for the poller: a
// login, a version probe, an incremental sync and a tracker list.
type fakeQbit struct {
	*httptest.Server

	mu        sync.Mutex
	torrents  map[string]map[string]any
	removed   []string
	rid       int64
	fullNext  bool
	failing   bool
	syncCalls int
}

func newFakeQbit(t *testing.T) *fakeQbit {
	t.Helper()
	f := &fakeQbit{torrents: map[string]map[string]any{}, fullNext: true}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if f.isFailing() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "s"})
		w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/webapiVersion", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("2.11.0"))
	})
	mux.HandleFunc("/api/v2/app/version", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("v5.0.0"))
	})
	mux.HandleFunc("/api/v2/sync/maindata", func(w http.ResponseWriter, r *http.Request) {
		if f.isFailing() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.syncCalls++
		f.rid++

		payload := map[string]any{"rid": f.rid, "full_update": f.fullNext}
		if len(f.torrents) > 0 {
			payload["torrents"] = f.torrents
		}
		if len(f.removed) > 0 {
			payload["torrents_removed"] = f.removed
		}
		// A partial update is consumed once, as the real server does.
		if !f.fullNext {
			f.torrents = map[string]map[string]any{}
			f.removed = nil
		}
		f.fullNext = false
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.HandleFunc("/api/v2/torrents/trackers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"url":"https://announce.example.org/key/announce","status":2,"msg":""}]`)
	})

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeQbit) isFailing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failing
}

func (f *fakeQbit) setFailing(v bool) {
	f.mu.Lock()
	f.failing = v
	f.mu.Unlock()
}

// seed publishes a full snapshot on the next sync.
func (f *fakeQbit) seed(torrents map[string]map[string]any) {
	f.mu.Lock()
	f.torrents = torrents
	f.fullNext = true
	f.removed = nil
	f.mu.Unlock()
}

// patch publishes a partial update on the next sync.
func (f *fakeQbit) patch(hash string, fields map[string]any) {
	f.mu.Lock()
	f.torrents = map[string]map[string]any{hash: fields}
	f.fullNext = false
	f.mu.Unlock()
}

func (f *fakeQbit) remove(hash string) {
	f.mu.Lock()
	f.torrents = map[string]map[string]any{}
	f.removed = []string{hash}
	f.fullNext = false
	f.mu.Unlock()
}

type harness struct {
	store *store.Store
	hub   *sse.Hub
	pool  *Pool
	inst  model.Instance
}

func newHarness(t *testing.T, fake *fakeQbit) *harness {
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

	in, err := st.CreateInstance(context.Background(), model.Instance{
		Name: "fake", BaseURL: fake.URL, Username: "admin", Password: "pw",
		Enabled: true, PollInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	hub := sse.NewHub(sse.Options{Log: zerolog.Nop(), CoalesceInterval: 10 * time.Millisecond})
	cfg := config.Poll{
		Interval: 20 * time.Millisecond, TrackerRefresh: 30 * time.Millisecond,
		Timeout: 3 * time.Second, BackoffMin: 10 * time.Millisecond,
		BackoffMax: 50 * time.Millisecond, MaxConcurrentInstances: 4,
	}
	return &harness{
		store: st,
		hub:   hub,
		pool:  New(st, hub, qbit.NewPool(), cfg, zerolog.Nop()),
		inst:  in,
	}
}

// eventually polls a condition rather than sleeping a fixed amount, so the
// test is neither flaky nor slower than it needs to be.
func eventually(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestPollerMirrorsTorrents(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{
		"aaa": {"name": "Alpha", "size": float64(1024), "state": "stalledUP",
			"ratio": 1.5, "uploaded": float64(2048), "added_on": float64(1700000000)},
		"bbb": {"name": "Beta", "size": float64(2048), "state": "downloading"},
	})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.pool.Run(ctx)

	eventually(t, "both torrents to be mirrored", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 2
	})

	page, err := h.store.QueryTorrents(ctx, store.Filter{Sort: "name"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Name != "Alpha" || page.Items[0].Ratio != 1.5 {
		t.Fatalf("mirrored row is wrong: %+v", page.Items[0])
	}
	if page.Items[0].StateGroup != "seeding" || page.Items[1].StateGroup != "downloading" {
		t.Fatalf("state groups: %q, %q", page.Items[0].StateGroup, page.Items[1].StateGroup)
	}

	// The instance should be marked healthy with its probed version.
	eventually(t, "instance to report ok", func() bool {
		in, err := h.store.GetInstance(ctx, h.inst.ID)
		return err == nil && in.State == model.InstanceOK && in.APIVersion == "2.11.0"
	})
}

func TestPollerPublishesPartialDeltas(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{
		"aaa": {"name": "Alpha", "size": float64(1024), "state": "stalledUP", "upspeed": float64(0)},
	})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.pool.Run(ctx)

	eventually(t, "the first sync", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1
	})

	client := h.hub.Subscribe(store.Filter{}, 0)
	defer client.Close()

	fake.patch("aaa", map[string]any{"upspeed": float64(4096)})

	// Specifically the delta carrying the new speed — not whichever delta
	// arrives first.
	delta := waitForDelta(t, client, func(d model.Delta) bool {
		for _, entry := range d.Changed {
			if entry["up_speed"] == float64(4096) {
				return true
			}
		}
		return false
	})
	if len(delta.Changed) != 1 {
		t.Fatalf("delta carried %d changes, want 1: %+v", len(delta.Changed), delta)
	}
	entry := delta.Changed[0]
	if entry["hash"] != "aaa" {
		t.Fatalf("delta is for %v", entry["hash"])
	}
	// Only the field that moved travels, plus the key.
	if _, ok := entry["up_speed"]; !ok {
		t.Fatalf("delta is missing up_speed: %+v", entry)
	}
	if _, ok := entry["name"]; ok {
		t.Fatalf("delta carried an unchanged field: %+v", entry)
	}

	eventually(t, "the store to reflect the new speed", func() bool {
		tor, err := h.store.GetTorrent(ctx, model.TorrentRef{Instance: h.inst.ID, Hash: "aaa"})
		return err == nil && tor.UpSpeed == 4096
	})
}

func TestPollerPublishesRemovals(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{"aaa": {"name": "Alpha", "state": "stalledUP"}})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.pool.Run(ctx)

	eventually(t, "the first sync", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1
	})

	client := h.hub.Subscribe(store.Filter{}, 0)
	defer client.Close()
	fake.remove("aaa")

	delta := waitForDelta(t, client, func(d model.Delta) bool { return len(d.Removed) > 0 })
	if len(delta.Removed) != 1 || delta.Removed[0].Hash != "aaa" {
		t.Fatalf("removal not published: %+v", delta)
	}
	eventually(t, "the row to disappear", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 0
	})
}

// An unreachable instance must dim its rows, not hide them: "I cannot see
// it" and "it is gone" have to look different.
func TestUnreachableInstanceMarksRowsStale(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{"aaa": {"name": "Alpha", "state": "stalledUP"}})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.pool.Run(ctx)

	eventually(t, "the first sync", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1
	})

	fake.setFailing(true)
	eventually(t, "the instance to be marked unreachable", func() bool {
		in, err := h.store.GetInstance(ctx, h.inst.ID)
		return err == nil && in.State == model.InstanceUnreachable
	})
	eventually(t, "rows to be flagged stale", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1 && page.Items[0].Stale
	})

	// Recovery clears the flag and forces a full resync.
	fake.seed(map[string]map[string]any{"aaa": {"name": "Alpha", "state": "stalledUP"}})
	fake.setFailing(false)
	eventually(t, "the instance to recover", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1 && !page.Items[0].Stale
	})
}

func TestTrackerAttributionRunsOnTheSlowCadence(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{"aaa": {"name": "Alpha", "state": "stalledUP"}})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	id, err := h.store.UpsertTracker(ctx, model.Tracker{Slug: "example", Name: "Example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddTrackerHost(ctx, id, "announce.example.org"); err != nil {
		t.Fatal(err)
	}

	go h.pool.Run(ctx)

	eventually(t, "the torrent to be attributed", func() bool {
		tor, err := h.store.GetTorrent(ctx, model.TorrentRef{Instance: h.inst.ID, Hash: "aaa"})
		return err == nil && tor.Tracker != nil && tor.Tracker.Slug == "example"
	})
}

// A disabled instance stops being polled without being forgotten.
func TestDisablingAnInstanceStopsPolling(t *testing.T) {
	fake := newFakeQbit(t)
	fake.seed(map[string]map[string]any{"aaa": {"name": "Alpha", "state": "stalledUP"}})

	h := newHarness(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.pool.Run(ctx)

	eventually(t, "the first sync", func() bool {
		page, err := h.store.QueryTorrents(ctx, store.Filter{})
		return err == nil && len(page.Items) == 1
	})

	in, err := h.store.GetInstance(ctx, h.inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	in.Enabled = false
	in.Password = "" // keep the stored credential
	if err := h.store.UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	h.pool.Reload()

	eventually(t, "polling to stop", func() bool {
		fake.mu.Lock()
		before := fake.syncCalls
		fake.mu.Unlock()
		time.Sleep(150 * time.Millisecond)
		fake.mu.Lock()
		after := fake.syncCalls
		fake.mu.Unlock()
		return before == after
	})

	// The mirrored rows survive: disabling is not deleting.
	page, err := h.store.QueryTorrents(ctx, store.Filter{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("mirrored rows were lost: %v, %d", err, len(page.Items))
	}
}

// waitForDelta reads frames until one satisfies match, skipping keepalives.
//
// A matcher rather than "the next delta" because the poller writes the
// store before it publishes: a subscriber can still receive the first full
// update after the row is already visible, so a test looking for a
// specific change has to say which one it means.
func waitForDelta(t *testing.T, client *sse.Client, match func(model.Delta) bool) model.Delta {
	t.Helper()
	if match == nil {
		match = func(model.Delta) bool { return true }
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-client.Events():
			if !ok {
				t.Fatal("event stream closed")
			}
			text := string(frame)
			if !strings.HasPrefix(text, "event: torrents") {
				continue
			}
			_, data, _ := strings.Cut(text, "data: ")
			var delta model.Delta
			if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &delta); err != nil {
				t.Fatalf("decoding delta %q: %v", data, err)
			}
			if delta.Empty() || !match(delta) {
				continue
			}
			return delta
		case <-deadline:
			t.Fatal("timed out waiting for a torrents delta")
		}
	}
}
