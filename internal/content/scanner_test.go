package content

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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

// bencode helpers. Deliberately duplicated from torrentfile's tests rather
// than exported from that package: a test helper is not API, and ten lines
// of bencode is cheaper than widening a package's surface for a test.
func bstr(s string) string { return strconv.Itoa(len(s)) + ":" + s }

// buildTorrent returns a .torrent and its real infohash.
func buildTorrent(name string, sizes []int64, pieces string) ([]byte, string) {
	var files string
	for i, size := range sizes {
		files += "d" + bstr("length") + "i" + strconv.FormatInt(size, 10) + "e" +
			bstr("path") + "l" + bstr(fmt.Sprintf("file%d.bin", i)) + "e" + "e"
	}
	info := "d" +
		bstr("files") + "l" + files + "e" +
		bstr("name") + bstr(name) +
		bstr("piece length") + "i16384e" +
		bstr("pieces") + bstr(pieces) +
		"e"
	body := "d" + bstr("announce") + bstr("https://t.example/announce") +
		bstr("info") + info + "e"

	sum := sha1.Sum([]byte(info))
	return []byte(body), hex.EncodeToString(sum[:])
}

// fakeQbit serves logins and exports.
type fakeQbit struct {
	*httptest.Server

	mu      sync.Mutex
	files   map[string][]byte
	exports map[string]int
	status  int
}

func newFakeQbit(t *testing.T) *fakeQbit {
	t.Helper()
	f := &fakeQbit{files: map[string][]byte{}, exports: map[string]int{}}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/auth/login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "s"})
		w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/webapiVersion", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("2.11.0"))
	})
	mux.HandleFunc("/api/v2/app/version", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("v5.0.0"))
	})
	mux.HandleFunc("/api/v2/torrents/export", func(w http.ResponseWriter, r *http.Request) {
		hash := r.URL.Query().Get("hash")
		f.mu.Lock()
		f.exports[hash]++
		status, data := f.status, f.files[hash]
		f.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if data == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(data)
	})

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeQbit) add(hash string, data []byte) {
	f.mu.Lock()
	f.files[hash] = data
	f.mu.Unlock()
}

func (f *fakeQbit) exportCount(hash string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exports[hash]
}

func (f *fakeQbit) totalExports() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.exports {
		n += c
	}
	return n
}

func (f *fakeQbit) setStatus(status int) {
	f.mu.Lock()
	f.status = status
	f.mu.Unlock()
}

type harness struct {
	store   *store.Store
	fake    *fakeQbit
	scanner *Scanner
	inst    model.Instance
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()

	box, err := secret.New(secret.GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(t.TempDir(), "tm.db"), Log: zerolog.Nop(), Box: box,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	fake := newFakeQbit(t)
	in, err := st.CreateInstance(ctx, model.Instance{
		Name: "alpha", BaseURL: fake.URL, Username: "admin", Password: "pw", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	return &harness{store: st, fake: fake, inst: in, scanner: newScanner(st, fake)}
}

func newScanner(st *store.Store, fake *fakeQbit) *Scanner {
	return NewScanner(st, sse.NewHub(sse.Options{Log: zerolog.Nop()}), qbit.NewPool(),
		config.Content{Enabled: true, Batch: 50, Interval: time.Millisecond,
			IdleInterval: time.Millisecond, MaxAttempts: 6},
		5*time.Second, zerolog.Nop())
}

// seed puts a torrent in the mirror and its .torrent in the fake instance.
func (h *harness) seed(t *testing.T, instance int64, name string, sizes []int64, pieces string) string {
	t.Helper()
	data, hash := buildTorrent(name, sizes, pieces)
	h.fake.add(hash, data)

	err := h.store.UpsertTorrents(context.Background(), instance, []model.Torrent{{
		Hash: hash, Name: name, State: "stalledUP",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

const pieces20 = "aaaaaaaaaaaaaaaaaaaa"

func TestScanComputesIdentity(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	hash := h.seed(t, h.inst.ID, "Some.Release", []int64{1000, 2000}, pieces20)

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.ContentFor(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.ContentOK {
		t.Fatalf("status = %q: %s", got.Status, got.LastError)
	}
	if got.LayoutKey == "" || got.PieceDigest == "" {
		t.Fatalf("keys not computed: %+v", got)
	}
	if got.FileCount != 2 || got.ContentSize != 3000 {
		t.Fatalf("shape = %d files, %d bytes", got.FileCount, got.ContentSize)
	}
	if got.Algo != Algo {
		t.Fatalf("algo = %d, want %d", got.Algo, Algo)
	}
}

// Two torrents with the same file sizes are the same content even when
// their names and folders differ — the whole point of the feature.
func TestScanGroupsCrossSeeds(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	a := h.seed(t, h.inst.ID, "Some.Release-GRP", []int64{1000, 2000}, pieces20)
	b := h.seed(t, h.inst.ID, "Some Release GRP", []int64{1000, 2000}, pieces20)
	// Different content, same file count.
	h.seed(t, h.inst.ID, "Other.Release", []int64{1000, 2001}, pieces20)

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}

	ca, err := h.store.ContentFor(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := h.store.ContentFor(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if ca.LayoutKey != cb.LayoutKey {
		t.Fatal("the cross-seed pair did not group")
	}

	page, err := h.store.ContentGroups(ctx, store.GroupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("groups = %+v, want exactly the cross-seed pair", page.Items)
	}
	if !page.Items[0].Verified {
		t.Fatal("identical piece hashes should verify the group")
	}
}

// Pause is persisted, so a scan running in one process stops when another
// flips the flag.
func TestScanHonoursPause(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for i := range 3 {
		h.seed(t, h.inst.ID, fmt.Sprintf("Release%d", i), []int64{int64(i + 1)}, pieces20)
	}

	if err := h.store.SetScanPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	done, err := h.scanner.Batch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if done != 0 || h.fake.totalExports() != 0 {
		t.Fatalf("a paused scan exported %d torrents", h.fake.totalExports())
	}

	if err := h.store.SetScanPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if done, err = h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	if done != 3 {
		t.Fatalf("resumed scan did %d, want 3", done)
	}
}

// The cursor lives in the database, so a brand-new Scanner picks up where
// the last one stopped instead of re-exporting everything.
func TestScanResumesAfterRestart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for i := range 6 {
		h.seed(t, h.inst.ID, fmt.Sprintf("Release%d", i), []int64{int64(i + 1)}, pieces20)
	}

	small := newScanner(h.store, h.fake)
	small.cfg.Batch = 2
	if _, err := small.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	after := h.fake.totalExports()
	if after != 2 {
		t.Fatalf("first batch exported %d, want 2", after)
	}

	// A different Scanner instance, as a restart would create.
	restarted := newScanner(h.store, h.fake)
	restarted.cfg.Batch = 2
	if _, err := restarted.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.totalExports() != 4 {
		t.Fatalf("total exports = %d, want 4 — the restart re-did work",
			h.fake.totalExports())
	}
	for hash, n := range h.fake.exports {
		if n > 1 {
			t.Fatalf("hash %s was exported %d times", hash, n)
		}
	}
}

// The identity is a property of the infohash, so a torrent on two
// instances costs one export, not two.
func TestScanExportsAHashOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	second, err := h.store.CreateInstance(ctx, model.Instance{
		Name: "beta", BaseURL: h.fake.URL, Username: "admin", Password: "pw", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	hash := h.seed(t, h.inst.ID, "Shared", []int64{1000}, pieces20)
	if err := h.store.UpsertTorrents(ctx, second.ID, []model.Torrent{{
		Hash: hash, Name: "Shared", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	if n := h.fake.exportCount(hash); n != 1 {
		t.Fatalf("exported %d times for one hash on two instances", n)
	}
}

// A failing export must be recorded and retried later, never stall the
// sweep.
func TestScanRecordsATransientFailure(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	hash := h.seed(t, h.inst.ID, "Release", []int64{1000}, pieces20)
	h.fake.setStatus(http.StatusInternalServerError)

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatalf("one failing export failed the whole batch: %v", err)
	}
	got, err := h.store.ContentFor(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.ContentRetry {
		t.Fatalf("status = %q, want retry", got.Status)
	}
	if got.LastError == "" || got.Attempts != 1 {
		t.Fatalf("failure not recorded: %+v", got)
	}

	// It recovers once the instance does.
	h.fake.setStatus(0)
	if _, err := h.store.RearmContent(ctx, []string{hash}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = h.store.ContentFor(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.ContentOK {
		t.Fatalf("status = %q after recovery: %s", got.Status, got.LastError)
	}
}

// Unparseable metadata will not parse differently next time.
func TestScanMarksGarbageUnsupported(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if err := h.store.UpsertTorrents(ctx, h.inst.ID, []model.Torrent{{
		Hash: "deadbeef", Name: "Broken", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	h.fake.add("deadbeef", []byte("this is not bencode"))

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.ContentFor(ctx, "deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.ContentUnsupported {
		t.Fatalf("status = %q, want unsupported", got.Status)
	}
}

// An instance handing back the wrong file would poison a group silently.
func TestScanRejectsAMismatchedExport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if err := h.store.UpsertTorrents(ctx, h.inst.ID, []model.Torrent{{
		Hash: "aaaaaaaabbbbbbbbcccc", Name: "Release", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	// Valid bencode, but it describes a different torrent.
	other, _ := buildTorrent("Something.Else", []int64{1}, pieces20)
	h.fake.add("aaaaaaaabbbbbbbbcccc", other)

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.ContentFor(ctx, "aaaaaaaabbbbbbbbcccc")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.ContentUnsupported {
		t.Fatalf("status = %q, want unsupported", got.Status)
	}
	if !strings.Contains(got.LastError, "export returned") {
		t.Fatalf("reason = %q", got.LastError)
	}
	if got.LayoutKey != "" {
		t.Fatal("a mismatched export contributed a key")
	}
}

// A disabled instance must not stall the sweep.
func TestScanSkipsDisabledInstances(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seed(t, h.inst.ID, "Release", []int64{1000}, pieces20)

	in, err := h.store.GetInstance(ctx, h.inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	in.Enabled = false
	in.Password = ""
	if err := h.store.UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.totalExports() != 0 {
		t.Fatal("a disabled instance was contacted")
	}
	// And the sweep still advanced rather than sticking.
	state, err := h.store.ScanState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Sweep == 0 && state.Cursor == "" {
		t.Fatal("the sweep made no progress")
	}
}

func TestScanSweepWrapsAround(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seed(t, h.inst.ID, "Release", []int64{1000}, pieces20)

	if _, err := h.scanner.Batch(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := h.store.ScanState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A batch that found less than a full batch has reached the end, so
	// the cursor resets and the sweep counter advances.
	if state.Cursor != "" {
		t.Fatalf("cursor = %q, want a reset at the end of the sweep", state.Cursor)
	}
	if state.Sweep != 1 {
		t.Fatalf("sweep = %d, want 1", state.Sweep)
	}
}

func TestScannerDisabledDoesNothing(t *testing.T) {
	h := newHarness(t)
	h.seed(t, h.inst.ID, "Release", []int64{1000}, pieces20)
	h.scanner.cfg.Enabled = false

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h.scanner.Run(ctx) // returns immediately

	if h.fake.totalExports() != 0 {
		t.Fatal("a disabled scanner exported something")
	}
}
