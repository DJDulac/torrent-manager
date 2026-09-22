package upload

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/store"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

func bstr(s string) string { return strconv.Itoa(len(s)) + ":" + s }

func buildTorrent(name string, sizes []int64) ([]byte, string) {
	var files string
	for i, size := range sizes {
		files += "d" + bstr("length") + "i" + strconv.FormatInt(size, 10) + "e" +
			bstr("path") + "l" + bstr("file"+strconv.Itoa(i)+".bin") + "e" + "e"
	}
	info := "d" + bstr("files") + "l" + files + "e" +
		bstr("name") + bstr(name) +
		bstr("piece length") + "i16384e" +
		bstr("pieces") + bstr("aaaaaaaaaaaaaaaaaaaa") + "e"
	body := "d" + bstr("announce") + bstr("https://source.example/SECRETPASSKEY/announce") +
		bstr("info") + info + "e"

	sum := sha1.Sum([]byte(info))
	return []byte(body), hex.EncodeToString(sum[:])
}

type harness struct {
	store   *store.Store
	service *Service
	inst    model.Instance
	files   map[string][]byte
	fail    map[int64]bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	h := &harness{files: map[string][]byte{}, fail: map[int64]bool{}}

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
	h.store = st

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/auth/login", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/webapiVersion", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("2.11.0"))
	})
	mux.HandleFunc("/api/v2/app/version", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("v5.0.0"))
	})
	mux.HandleFunc("/api/v2/torrents/export", func(w http.ResponseWriter, r *http.Request) {
		data := h.files[r.URL.Query().Get("hash")]
		if data == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(data)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	in, err := st.CreateInstance(ctx, model.Instance{
		Name: "alpha", BaseURL: srv.URL, Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.inst = in
	h.service = New(st, qbit.NewPool(), 5*time.Second, "test", zerolog.Nop())
	return h
}

// seedGroup puts one release on one tracker and leaves another tracker
// without it, which is the situation the whole feature exists for.
func (h *harness) seedGroup(t *testing.T, layoutKey string) string {
	t.Helper()
	ctx := context.Background()

	data, hash := buildTorrent("Some.Release.2024.2160p.REMUX-GRP", []int64{1 << 30, 4096})
	h.files[hash] = data

	if err := h.store.UpsertTorrents(ctx, h.inst.ID, []model.Torrent{{
		Hash: hash, Name: "Some.Release.2024.2160p.REMUX-GRP", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	// Present on "source", missing from "target".
	for _, slug := range []string{"source", "target"} {
		id, err := h.store.UpsertTracker(ctx, model.Tracker{Slug: slug, Name: strings.ToTitle(slug)})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.AddTrackerHost(ctx, id, slug+".example"); err != nil {
			t.Fatal(err)
		}
	}
	err := h.store.SetTorrentTrackers(ctx, model.TorrentRef{Instance: h.inst.ID, Hash: hash},
		[]model.TorrentTracker{{URL: "https://source.example/k/announce", Host: "source.example", Status: 2}})
	if err != nil {
		t.Fatal(err)
	}
	// A second torrent on the same tracker keeps "target" in the
	// denominator without holding this content.
	if err := h.store.UpsertTorrents(ctx, h.inst.ID, []model.Torrent{{
		Hash: "elsewhere", Name: "Other", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	err = h.store.SetTorrentTrackers(ctx, model.TorrentRef{Instance: h.inst.ID, Hash: "elsewhere"},
		[]model.TorrentTracker{{URL: "https://target.example/k/announce", Host: "target.example", Status: 2}})
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range []struct{ hash, layout string }{{hash, layoutKey}, {"elsewhere", "other"}} {
		if err := h.store.SaveContent(ctx, model.Content{
			InfoHash: entry.hash, Status: model.ContentOK, Algo: 1,
			LayoutKey: entry.layout, LooseKey: "loose-" + entry.layout,
			PieceDigest: "digest-" + entry.layout, FileCount: 2, ContentSize: 1<<30 + 4096,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A second member so the group is listable.
	if err := h.store.UpsertTorrents(ctx, h.inst.ID, []model.Torrent{{
		Hash: hash + "b", Name: "Some.Release.2024.2160p.REMUX-GRP", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	h.files[hash+"b"] = data
	if err := h.store.SaveContent(ctx, model.Content{
		InfoHash: hash + "b", Status: model.ContentOK, Algo: 1,
		LayoutKey: layoutKey, LooseKey: "loose-" + layoutKey,
		PieceDigest: "digest-" + layoutKey, FileCount: 2, ContentSize: 1<<30 + 4096,
	}); err != nil {
		t.Fatal(err)
	}
	return hash
}

func (h *harness) setTemplate(t *testing.T, slug string, mutate func(*model.UploadTemplate)) {
	t.Helper()
	tmpl := model.UploadTemplate{TrackerSlug: slug, Enabled: true, SetPrivate: true}
	if mutate != nil {
		mutate(&tmpl)
	}
	if err := h.store.SetUploadTemplate(context.Background(), tmpl); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareProducesEverythingTheFormNeeds(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) {
		tmpl.SourceFlag = "TARGET"
		tmpl.AnnounceURL = "https://target.example/MYPASSKEY/announce"
		tmpl.UploadURL = "https://target.example/upload.php"
	})

	out, err := h.service.Prepare(ctx, Request{
		LayoutKey: "layoutA", Tracker: "target",
		Draft:    model.ContentDraft{MediaInfo: "Video: HEVC"},
		Category: "2045",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Title != "Some.Release.2024.2160p.REMUX-GRP" {
		t.Fatalf("title = %q", out.Title)
	}
	if !strings.Contains(out.Description, "Video: HEVC") {
		t.Fatalf("the pasted mediainfo did not reach the description:\n%s", out.Description)
	}
	if out.UploadURL != "https://target.example/upload.php" {
		t.Fatalf("upload url = %q", out.UploadURL)
	}
	if !out.Torrent.InfoChanged {
		t.Fatal("a source flag should change the infohash")
	}
	if !strings.HasSuffix(out.Torrent.Filename, ".target.torrent") {
		t.Fatalf("filename = %q", out.Torrent.Filename)
	}
}

// The prepared .torrent must not carry the source tracker's passkey.
func TestPreparedTorrentDropsTheSourceAnnounce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) {
		tmpl.AnnounceURL = "https://target.example/MYPASSKEY/announce"
	})

	data, _, err := h.service.Torrent(ctx, Request{LayoutKey: "layoutA", Tracker: "target"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "SECRETPASSKEY") {
		t.Fatal("the source tracker's passkey survived into the prepared torrent")
	}
	meta, err := torrentfile.ParseMeta(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.Announce) != 1 || !strings.Contains(meta.Announce[0], "MYPASSKEY") {
		t.Fatalf("announce = %v, want the target tracker's", meta.Announce)
	}
	if !meta.Private {
		t.Fatal("set_private defaulted on but the flag is not set")
	}
}

// What Prepare reports must be what downloads, or the operator checks one
// infohash and uploads another.
func TestPrepareAndDownloadAgree(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) { tmpl.SourceFlag = "TARGET" })

	req := Request{LayoutKey: "layoutA", Tracker: "target"}
	prepared, err := h.service.Prepare(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	data, filename, err := h.service.Torrent(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if filename != prepared.Torrent.Filename {
		t.Fatalf("filename %q vs %q", filename, prepared.Torrent.Filename)
	}
	if len(data) != prepared.Torrent.SizeBytes {
		t.Fatalf("size %d vs %d", len(data), prepared.Torrent.SizeBytes)
	}
	info, err := torrentfile.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if info.InfoHash != prepared.Torrent.InfoHash {
		t.Fatalf("downloaded %s, prepare reported %s", info.InfoHash, prepared.Torrent.InfoHash)
	}
}

// Warnings inform; they never block. Each one names something the operator
// can act on.
func TestWarningsCoverTheCommonMistakes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) {
		tmpl.MinDescription = 100000
	})

	out, err := h.service.Prepare(ctx, Request{LayoutKey: "layoutA", Tracker: "target"})
	if err != nil {
		t.Fatalf("warnings must not block: %v", err)
	}
	joined := strings.Join(out.Warnings, "\n")
	for _, want := range []string{"announce URL", "source flag", "mediainfo", "category", "at least"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no warning mentions %q:\n%s", want, joined)
		}
	}
}

func TestDraftIsRememberedAgainstTheContent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", nil)
	h.setTemplate(t, "source", nil)

	_, err := h.service.Prepare(ctx, Request{
		LayoutKey: "layoutA", Tracker: "target", SaveDraft: true,
		Draft: model.ContentDraft{MediaInfo: "Video: HEVC", Screenshots: "[img]x[/img]"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// The second tracker gets it for free — the point of keying drafts by
	// content rather than by tracker.
	draft, err := h.store.ContentDraft(ctx, "layoutA")
	if err != nil {
		t.Fatal(err)
	}
	if draft.MediaInfo != "Video: HEVC" || draft.Screenshots != "[img]x[/img]" {
		t.Fatalf("draft = %+v", draft)
	}
}

func TestPrepareRefusesADisabledTracker(t *testing.T) {
	h := newHarness(t)
	h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) { tmpl.Enabled = false })

	_, err := h.service.Prepare(context.Background(), Request{LayoutKey: "layoutA", Tracker: "target"})
	if err == nil || !strings.Contains(err.Error(), "turned off") {
		t.Fatalf("err = %v", err)
	}
}

func TestPrepareRejectsMissingArguments(t *testing.T) {
	h := newHarness(t)
	for _, req := range []Request{
		{Tracker: "target"},
		{LayoutKey: "layoutA"},
	} {
		if _, err := h.service.Prepare(context.Background(), req); err == nil {
			t.Fatalf("%+v was accepted", req)
		}
	}
}

func TestPrepareUnknownGroup(t *testing.T) {
	h := newHarness(t)
	h.seedGroup(t, "layoutA")
	_, err := h.service.Prepare(context.Background(), Request{LayoutKey: "nope", Tracker: "target"})
	if err != store.ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// A member on an unreachable instance must not stop the preparation when
// another member can be exported.
func TestPrepareFailsOverToAnotherMember(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	hash := h.seedGroup(t, "layoutA")
	h.setTemplate(t, "target", nil)

	// The first member's export disappears; the second still works.
	delete(h.files, hash)

	out, err := h.service.Prepare(ctx, Request{LayoutKey: "layoutA", Tracker: "target"})
	if err != nil {
		t.Fatalf("preparation did not fail over: %v", err)
	}
	if out.Source.Hash != hash+"b" {
		t.Fatalf("source = %q, want the member that could be exported", out.Source.Hash)
	}
}

func TestUploadTemplateRoundTripAndAnnounceSecrecy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")

	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) {
		tmpl.AnnounceURL = "https://target.example/MYPASSKEY/announce"
		tmpl.SourceFlag = "TARGET"
	})
	got, err := h.store.UploadTemplate(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	if got.AnnounceURL != "https://target.example/MYPASSKEY/announce" {
		t.Fatalf("announce did not round-trip: %q", got.AnnounceURL)
	}
	if !got.AnnounceSet {
		t.Fatal("AnnounceSet should say one is stored")
	}

	// Saving without an announce keeps the stored one, so the UI never has
	// to round-trip a passkey.
	h.setTemplate(t, "target", func(tmpl *model.UploadTemplate) { tmpl.SourceFlag = "CHANGED" })
	got, err = h.store.UploadTemplate(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	if got.AnnounceURL == "" {
		t.Fatal("saving without an announce silently deleted the stored one")
	}
	if got.SourceFlag != "CHANGED" {
		t.Fatalf("source flag = %q", got.SourceFlag)
	}

	// Clearing is explicit.
	if err := h.store.ClearUploadAnnounce(ctx, "target"); err != nil {
		t.Fatal(err)
	}
	got, err = h.store.UploadTemplate(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	if got.AnnounceURL != "" || got.AnnounceSet {
		t.Fatalf("announce survived an explicit clear: %+v", got)
	}
}

// A tracker with no template configured must still work, on the defaults.
func TestTrackerWithoutATemplateStillPrepares(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seedGroup(t, "layoutA")

	out, err := h.service.Prepare(ctx, Request{LayoutKey: "layoutA", Tracker: "target"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Title == "" || out.Description == "" {
		t.Fatal("the built-in defaults produced nothing")
	}
}
