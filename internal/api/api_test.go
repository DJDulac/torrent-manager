package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/auth"
	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/poller"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
	"github.com/sblah/torrent-manager/internal/upload"
	"github.com/sblah/torrent-manager/web"
)

type testServer struct {
	*httptest.Server
	store  *store.Store
	client *http.Client
	csrf   string
}

func newTestServer(t *testing.T) *testServer {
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

	cfg := config.Default()
	cfg.Security.CookieSecure = false
	cfg.Metrics.Enabled = false

	hub := sse.NewHub(sse.Options{Log: zerolog.Nop()})
	clients := qbit.NewPool()
	authManager := auth.New(st, cfg.Security, nil)

	srv := New(Deps{
		Store:   st,
		Actions: action.New(st, clients, hub, cfg.Actions, cfg.Poll, zerolog.Nop()),
		Indexer: indexer.New(st, zerolog.Nop()),
		Auth:    authManager,
		Hub:     hub,
		Pollers: poller.New(st, hub, clients, cfg.Poll, zerolog.Nop()),
		Risk:    poller.NewRiskRunner(st, hub, zerolog.Nop()),
		Clients: clients,
		Upload:  upload.New(st, clients, cfg.Poll.Timeout, "test", zerolog.Nop()),
		Config:  cfg,
		Log:     zerolog.Nop(),
		Version: "test",
	})

	if err := authManager.SetPassword(context.Background(), "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}

	ts := &testServer{Server: httptest.NewServer(srv.Handler()), store: st}
	t.Cleanup(ts.Close)

	jar, err := newJar()
	if err != nil {
		t.Fatal(err)
	}
	// No redirect following: the index → login redirect is under test.
	ts.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return ts
}

func (ts *testServer) do(t *testing.T, method, path, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && ts.csrf != "" {
		req.Header.Set(auth.CSRFHeader, ts.csrf)
	}
	res, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (ts *testServer) login(t *testing.T) {
	t.Helper()
	res := ts.do(t, http.MethodPost, "/api/v1/auth/login",
		`{"username":"admin","password":"hunter2hunter2"}`)
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == auth.CSRFCookie {
			ts.csrf = c.Value
		}
	}
	if ts.csrf == "" {
		t.Fatal("no CSRF cookie issued")
	}
}

func decodeBody(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return out
}

func errorCode(t *testing.T, res *http.Response) string {
	t.Helper()
	body := decodeBody(t, res)
	e, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("response is not an error envelope: %+v", body)
	}
	code, _ := e["code"].(string)
	return code
}

func TestHealthzIsUnauthenticated(t *testing.T) {
	ts := newTestServer(t)
	res := ts.do(t, http.MethodGet, "/api/v1/healthz", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if got := decodeBody(t, res)["status"]; got != "ok" {
		t.Fatalf("status = %v", got)
	}
}

func TestProtectedEndpointsRequireASession(t *testing.T) {
	ts := newTestServer(t)
	for _, path := range []string{"/api/v1/torrents", "/api/v1/instances", "/api/v1/trackers", "/api/v1/stats"} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", path, res.StatusCode)
		}
		if code := errorCode(t, res); code != "unauthenticated" {
			t.Errorf("%s: code = %q", path, code)
		}
	}
}

func TestIndexRedirectsToLoginWhenSignedOut(t *testing.T) {
	ts := newTestServer(t)
	res := ts.do(t, http.MethodGet, "/", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); !strings.Contains(loc, "login.html") {
		t.Fatalf("Location = %q", loc)
	}
}

// The login page must work without a session — and without JavaScript, so
// a broken script cannot lock the operator out.
func TestLoginPageIsServedWithoutASession(t *testing.T) {
	ts := newTestServer(t)
	res := ts.do(t, http.MethodGet, "/login.html", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), `<form id="login-form" method="post"`) {
		t.Fatal("the login page does not contain a plain form post")
	}
}

func TestLoginThenReadTorrents(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/torrents", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)
	if _, ok := body["items"]; !ok {
		t.Fatalf("response has no items: %+v", body)
	}
	if _, ok := body["revision"]; !ok {
		t.Fatalf("response has no revision: %+v", body)
	}
}

func TestMutationsRequireCSRF(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	saved := ts.csrf
	ts.csrf = "" // omit the header
	res := ts.do(t, http.MethodPost, "/api/v1/torrents/actions",
		`{"action":"start","targets":[{"instance":1,"hash":"abc"}]}`)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}
	if code := errorCode(t, res); code != "csrf" {
		t.Fatalf("code = %q", code)
	}
	ts.csrf = saved
}

func TestActionValidationErrors(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	cases := []struct {
		name, body, wantCode string
		wantStatus           int
	}{
		{
			name:       "unknown action",
			body:       `{"action":"explode","targets":[{"instance":1,"hash":"abc"}]}`,
			wantCode:   "validation",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "unknown target",
			body:       `{"action":"start","targets":[{"instance":1,"hash":"abc"}]}`,
			wantCode:   "validation",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "delete without confirmation",
			body:       `{"action":"delete","targets":[{"instance":1,"hash":"abc"}],"params":{"delete_files":true}}`,
			wantCode:   "confirmation_required",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "move without confirmation",
			body:       `{"action":"set_location","targets":[{"instance":1,"hash":"abc"}],"params":{"path":"/data"}}`,
			wantCode:   "confirmation_required",
			wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name:       "unknown field",
			body:       `{"action":"start","targets":[],"nonsense":true}`,
			wantCode:   "validation",
			wantStatus: http.StatusUnprocessableEntity,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ts.do(t, http.MethodPost, "/api/v1/torrents/actions", tc.body)
			if res.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.wantStatus)
			}
			if code := errorCode(t, res); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}
}

func TestErrorsCarryARequestID(t *testing.T) {
	ts := newTestServer(t)
	res := ts.do(t, http.MethodGet, "/api/v1/torrents", "")
	if res.Header.Get("X-Request-Id") == "" {
		t.Fatal("no X-Request-Id header")
	}
	body := decodeBody(t, res)
	details := body["error"].(map[string]any)["details"].(map[string]any)
	if details["request_id"] == "" {
		t.Fatal("the error envelope carries no request id")
	}
}

func TestInvalidFilterIsRejected(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, query := range []string{"?risk=nonsense", "?instance=abc", "?limit=0", "?sort=drop"} {
		res := ts.do(t, http.MethodGet, "/api/v1/torrents"+query, "")
		if res.StatusCode == http.StatusOK {
			t.Errorf("%s was accepted", query)
			res.Body.Close()
			continue
		}
		res.Body.Close()
	}
}

// Announce URLs contain the tracker passkey; the API must never return one.
func TestAnnounceURLsAreMasked(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	ctx := context.Background()

	in, err := ts.store.CreateInstance(ctx, model.Instance{
		Name: "alpha", BaseURL: "http://alpha:8080", Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertTorrents(ctx, in.ID, []model.Torrent{{
		Hash: "aaa", Name: "Release", State: "stalledUP",
	}}); err != nil {
		t.Fatal(err)
	}
	ref := model.TorrentRef{Instance: in.ID, Hash: "aaa"}
	err = ts.store.SetTorrentTrackers(ctx, ref, []model.TorrentTracker{{
		URL:  "https://announce.example.org/SUPERSECRETPASSKEY/announce",
		Host: "announce.example.org", Status: 2,
	}})
	if err != nil {
		t.Fatal(err)
	}

	res := ts.do(t, http.MethodGet, "/api/v1/torrents/"+itoa(in.ID)+"/aaa", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	raw, _ := io.ReadAll(res.Body)
	if strings.Contains(string(raw), "SUPERSECRETPASSKEY") {
		t.Fatal("the response leaked a tracker passkey")
	}
	if !strings.Contains(string(raw), "announce.example.org") {
		t.Fatal("the host should still be visible")
	}
}

// The stored instance password must never appear in an API response.
func TestInstancePasswordIsNeverReturned(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	_, err := ts.store.CreateInstance(context.Background(), model.Instance{
		Name: "alpha", BaseURL: "http://alpha:8080",
		Username: "u", Password: "SUPERSECRETPASSWORD", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res := ts.do(t, http.MethodGet, "/api/v1/instances", "")
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if strings.Contains(string(raw), "SUPERSECRETPASSWORD") {
		t.Fatal("the response leaked an instance password")
	}
}

func TestSearchWithoutProwlarrIsNotAnError(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/search?q=ubuntu", "")
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
	if code := errorCode(t, res); code != "prowlarr_not_configured" {
		t.Fatalf("code = %q", code)
	}
}

func TestStaticAssetsAreServed(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, path := range []string{"/css/tokens.css", "/js/main.js", "/js/table.js", "/assets/favicon.svg"} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d", path, res.StatusCode)
		}
		res.Body.Close()
	}
	res := ts.do(t, http.MethodGet, "/js/does-not-exist.js", "")
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("missing asset: status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{byte('0' + n%10)}, out...)
		n /= 10
	}
	return string(out)
}

func newJar() (http.CookieJar, error) { return cookiejar.New(nil) }

func TestOverviewReportsProcessAndTotals(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/overview?range=24h", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)

	for _, key := range []string{"app", "totals", "poll", "prowlarr", "retention", "activity", "series", "range"} {
		if _, ok := body[key]; !ok {
			t.Errorf("overview has no %q: %v", key, keysOf(body))
		}
	}
	app := body["app"].(map[string]any)
	for _, key := range []string{
		"version", "go_version", "started_at", "uptime_seconds",
		"schema_version", "db_size_bytes", "revision", "sessions", "sse_clients",
	} {
		if _, ok := app[key]; !ok {
			t.Errorf("app has no %q: %v", key, keysOf(app))
		}
	}
	if app["version"] != "test" {
		t.Fatalf("version = %v", app["version"])
	}
	// A fresh install has no Prowlarr, and that is not an error.
	if body["prowlarr"].(map[string]any)["configured"] != false {
		t.Fatal("prowlarr should report as unconfigured")
	}
}

func TestOverviewRejectsABadRange(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, bad := range []string{"?range=lots", "?range=0d", "?range=7y"} {
		res := ts.do(t, http.MethodGet, "/api/v1/overview"+bad, "")
		if res.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422", bad, res.StatusCode)
		}
		res.Body.Close()
	}
}

func TestOverviewRequiresASession(t *testing.T) {
	ts := newTestServer(t)
	res := ts.do(t, http.MethodGet, "/api/v1/overview", "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
	res.Body.Close()
}

func TestTrackerUsageEndpoint(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	ctx := context.Background()

	in, err := ts.store.CreateInstance(ctx, model.Instance{
		Name: "alpha", BaseURL: "http://alpha:8080", Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := ts.store.UpsertTracker(ctx, model.Tracker{Slug: "astra", Name: "AstraTorrent"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.store.AddTrackerHost(ctx, id, "astra.example"); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.UpsertTorrents(ctx, in.ID, []model.Torrent{{
		Hash: "aaa", Name: "Release", State: "stalledUP",
		Category: "movies", Tags: []string{"archive"},
	}}); err != nil {
		t.Fatal(err)
	}
	err = ts.store.SetTorrentTrackers(ctx, model.TorrentRef{Instance: in.ID, Hash: "aaa"},
		[]model.TorrentTracker{{URL: "https://astra.example/k/announce", Host: "astra.example", Status: 2}})
	if err != nil {
		t.Fatal(err)
	}

	res := ts.do(t, http.MethodGet, "/api/v1/trackers/astra/usage", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	items := decodeBody(t, res)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	entry := items[0].(map[string]any)
	if entry["category"] != "movies" {
		t.Fatalf("category = %v", entry["category"])
	}
	tags := entry["tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["tag"] != "archive" {
		t.Fatalf("tags = %v", tags)
	}
}

func TestTrackerUsageUnknownTracker(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/trackers/nope/usage", "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.StatusCode)
	}
	if code := errorCode(t, res); code != "not_found" {
		t.Fatalf("code = %q", code)
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ── Content groups ────────────────────────────────────────────────────────

// seedGroup puts two torrents carrying the same content on two trackers,
// and returns the group key.
func seedGroup(t *testing.T, ts *testServer, key string) {
	t.Helper()
	ctx := context.Background()

	in, err := ts.store.CreateInstance(ctx, model.Instance{
		Name: "alpha-" + key, BaseURL: "http://alpha:8080",
		Username: "u", Password: "p", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, slug := range []string{"alpha-tracker", "beta-tracker"} {
		hash := key + itoa(int64(i))
		if err := ts.store.UpsertTorrents(ctx, in.ID, []model.Torrent{{
			Hash: hash, Name: "Release " + key, State: "stalledUP",
		}}); err != nil {
			t.Fatal(err)
		}
		id, err := ts.store.UpsertTracker(ctx, model.Tracker{Slug: slug, Name: slug})
		if err != nil {
			t.Fatal(err)
		}
		host := slug + ".example"
		if err := ts.store.AddTrackerHost(ctx, id, host); err != nil {
			t.Fatal(err)
		}
		err = ts.store.SetTorrentTrackers(ctx, model.TorrentRef{Instance: in.ID, Hash: hash},
			[]model.TorrentTracker{{URL: "https://" + host + "/k/announce", Host: host, Status: 2}})
		if err != nil {
			t.Fatal(err)
		}
		err = ts.store.SaveContent(ctx, model.Content{
			InfoHash: hash, Status: model.ContentOK, Algo: 1,
			LayoutKey: key, LooseKey: "loose-" + key, PieceDigest: "digest-" + key,
			FileCount: 2, ContentSize: 1 << 30,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestContentGroupsEmptyIsAnEmptyList(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/content/groups", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)
	items, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("items is not a list: %#v", body["items"])
	}
	if len(items) != 0 {
		t.Fatalf("items = %v", items)
	}
}

func TestContentGroupsListAndDetail(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	res := ts.do(t, http.MethodGet, "/api/v1/content/groups", "")
	body := decodeBody(t, res)
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	group := items[0].(map[string]any)
	if group["key"] != "layoutA" {
		t.Fatalf("key = %v", group["key"])
	}
	if group["verified"] != true {
		t.Fatalf("a shared digest should verify: %v", group)
	}
	for _, field := range []string{"on", "missing_from", "hashes", "members", "variants"} {
		if _, ok := group[field]; !ok {
			t.Errorf("group has no %q", field)
		}
	}

	res = ts.do(t, http.MethodGet, "/api/v1/content/groups/layoutA", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d", res.StatusCode)
	}
	detail := decodeBody(t, res)
	torrents, ok := detail["torrents"].([]any)
	if !ok || len(torrents) != 2 {
		t.Fatalf("torrents = %#v", detail["torrents"])
	}
	member := torrents[0].(map[string]any)
	for _, field := range []string{"piece_digest", "variant", "verified"} {
		if _, ok := member[field]; !ok {
			t.Errorf("member has no %q", field)
		}
	}
	if _, ok := detail["related"].([]any); !ok {
		t.Fatalf("related is not a list: %#v", detail["related"])
	}
}

func TestContentGroupUnknownKeyIs404(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/content/groups/nope", "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.StatusCode)
	}
	if code := errorCode(t, res); code != "not_found" {
		t.Fatalf("code = %q", code)
	}
}

func TestContentGroupsRejectBadParameters(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, query := range []string{"?limit=0", "?min_hashes=nope", "?missing=maybe", "?cursor=!!"} {
		res := ts.do(t, http.MethodGet, "/api/v1/content/groups"+query, "")
		if res.StatusCode == http.StatusOK {
			t.Errorf("%s was accepted", query)
		}
		res.Body.Close()
	}
}

func TestContentScanStatusAndPause(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/content/scan", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)
	for _, field := range []string{"enabled", "paused", "pending", "scanned", "hashes", "groups"} {
		if _, ok := body[field]; !ok {
			t.Errorf("scan status has no %q", field)
		}
	}
	if body["paused"] != false {
		t.Fatal("a fresh install should not be paused")
	}

	// Pause is a write, so it needs the CSRF header.
	saved := ts.csrf
	ts.csrf = ""
	res = ts.do(t, http.MethodPost, "/api/v1/content/scan/pause", "")
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("pause without CSRF: status = %d, want 403", res.StatusCode)
	}
	res.Body.Close()
	ts.csrf = saved

	res = ts.do(t, http.MethodPost, "/api/v1/content/scan/pause", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("pause status = %d", res.StatusCode)
	}
	if decodeBody(t, res)["paused"] != true {
		t.Fatal("pause did not take")
	}
	// And it is persisted, not just reported.
	state, err := ts.store.ScanState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Paused {
		t.Fatal("pause was not written to the database")
	}

	res = ts.do(t, http.MethodPost, "/api/v1/content/scan/resume", "")
	if decodeBody(t, res)["paused"] != false {
		t.Fatal("resume did not take")
	}
}

func TestContentRescanNeedsTargets(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodPost, "/api/v1/content/rescan", `{}`)
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", res.StatusCode)
	}
	res.Body.Close()

	seedGroup(t, ts, "layoutA")
	res = ts.do(t, http.MethodPost, "/api/v1/content/rescan", `{"all":true}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if decodeBody(t, res)["rearmed"].(float64) != 2 {
		t.Fatal("rescan re-armed the wrong number of rows")
	}
}

func TestContentEndpointsRequireASession(t *testing.T) {
	ts := newTestServer(t)
	for _, path := range []string{
		"/api/v1/content/groups", "/api/v1/content/groups/x", "/api/v1/content/scan",
	} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", path, res.StatusCode)
		}
		res.Body.Close()
	}
}

// The torrent table must be filterable to one group, since that is how the
// Content view links back into it.
func TestTorrentsFilterByContentKey(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")
	seedGroup(t, ts, "layoutB")

	res := ts.do(t, http.MethodGet, "/api/v1/torrents?content_key=layoutA", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)
	if body["total"].(float64) != 2 {
		t.Fatalf("total = %v, want 2", body["total"])
	}
	for _, item := range body["items"].([]any) {
		if item.(map[string]any)["content_key"] != "layoutA" {
			t.Fatalf("leaked a row from another group: %v", item)
		}
	}
}

// ── Preparing uploads ─────────────────────────────────────────────────────

func TestUploadTemplateRoundTrip(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	res := ts.do(t, http.MethodGet, "/api/v1/trackers/alpha-tracker/upload", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body := decodeBody(t, res)
	// The defaults travel alongside, so the editor can show what a blank
	// field produces.
	defaults := body["defaults"].(map[string]any)
	if defaults["description"] == "" {
		t.Fatal("no default description offered")
	}

	res = ts.do(t, http.MethodPut, "/api/v1/trackers/alpha-tracker/upload",
		`{"source_flag":"ALPHA","announce_url":"https://alpha.example/SECRET/announce",
		  "description":"[b]{{ .Name }}[/b]","min_description":10,"upload_url":"https://alpha.example/upload"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("save status = %d: %v", res.StatusCode, decodeBody(t, res))
	}

	res = ts.do(t, http.MethodGet, "/api/v1/trackers/alpha-tracker/upload", "")
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	// The announce carries a passkey and must never come back out.
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("the API returned a stored announce URL")
	}
	if !strings.Contains(string(raw), `"announce_set":true`) {
		t.Fatalf("the response does not say an announce is stored: %s", raw)
	}
}

func TestUploadTemplateRejectsABrokenTemplate(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	res := ts.do(t, http.MethodPut, "/api/v1/trackers/alpha-tracker/upload",
		`{"description":"{{ .Name "}`)
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", res.StatusCode)
	}
	if code := errorCode(t, res); code != "validation" {
		t.Fatalf("code = %q", code)
	}
}

func TestUploadTemplateUnknownTracker(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/api/v1/trackers/nope/upload", "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.StatusCode)
	}
	res.Body.Close()
}

func TestDraftRoundTrip(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	res := ts.do(t, http.MethodPut, "/api/v1/content/groups/layoutA/draft",
		`{"mediainfo":"Video: HEVC","screenshots":"[img]x[/img]"}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}

	res = ts.do(t, http.MethodGet, "/api/v1/content/groups/layoutA/draft", "")
	body := decodeBody(t, res)
	if body["mediainfo"] != "Video: HEVC" {
		t.Fatalf("draft = %v", body)
	}
}

func TestUploadEndpointsNeedCSRF(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	saved := ts.csrf
	ts.csrf = ""
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/trackers/alpha-tracker/upload", `{}`},
		{http.MethodPut, "/api/v1/content/groups/layoutA/draft", `{}`},
		{http.MethodPost, "/api/v1/content/groups/layoutA/prepare", `{"tracker":"beta-tracker"}`},
	} {
		res := ts.do(t, c.method, c.path, c.body)
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s: status = %d, want 403", c.method, c.path, res.StatusCode)
		}
		res.Body.Close()
	}
	ts.csrf = saved
}

func TestUploadEndpointsRequireASession(t *testing.T) {
	ts := newTestServer(t)
	for _, path := range []string{
		"/api/v1/trackers/x/upload",
		"/api/v1/content/groups/x/draft",
		"/api/v1/content/groups/x/torrent",
	} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", path, res.StatusCode)
		}
		res.Body.Close()
	}
}

// Preparing needs a real instance to export from, which this harness has
// none of — but the failure must be an honest error, not a 500 or a
// half-built bundle.
func TestPrepareWithoutAReachableInstance(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)
	seedGroup(t, ts, "layoutA")

	res := ts.do(t, http.MethodPost, "/api/v1/content/groups/layoutA/prepare",
		`{"tracker":"beta-tracker"}`)
	if res.StatusCode == http.StatusOK {
		t.Fatal("preparing without a reachable instance reported success")
	}
	body := decodeBody(t, res)
	if _, ok := body["error"]; !ok {
		t.Fatalf("no error envelope: %v", body)
	}
}

// ── Routing ───────────────────────────────────────────────────────────────

// Every page has a real URL, so the server has to serve the application
// shell at each of them.
func TestAppRoutesServeTheShell(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, path := range []string{
		"/", "/overview", "/torrents", "/trackers", "/content", "/search", "/settings",
		"/content/9f2c3d",
	} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", path, res.StatusCode)
			res.Body.Close()
			continue
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if !strings.Contains(string(body), `id="view-overview"`) {
			t.Errorf("%s did not return the application shell", path)
		}
	}
}

// An allowlist, not a catch-all: a typo must 404 rather than render a
// working-looking page, and a mistyped asset must not come back as HTML
// with a 200.
func TestUnknownPathsAreNotTheApp(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	for _, path := range []string{"/nonsense", "/js/missing.js", "/css/nope.css", "/overview2"} {
		res := ts.do(t, http.MethodGet, path, "")
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, res.StatusCode)
		}
		res.Body.Close()
	}
}

// A real asset must win over the shell, or a deploy that lost a file would
// silently serve HTML where JavaScript was expected.
func TestAssetsStillWin(t *testing.T) {
	ts := newTestServer(t)
	ts.login(t)

	res := ts.do(t, http.MethodGet, "/js/router.js", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if strings.Contains(string(body), "<!doctype html>") {
		t.Fatal("an asset path returned the application shell")
	}
	if res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("Cache-Control = %q", res.Header.Get("Cache-Control"))
	}
}

// Signing in should return you to the page you asked for, not dump you on
// the dashboard.
func TestUnauthenticatedRouteRedirectsWithNext(t *testing.T) {
	ts := newTestServer(t)

	res := ts.do(t, http.MethodGet, "/trackers?q=example", "")
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.StatusCode)
	}
	location := res.Header.Get("Location")
	if !strings.Contains(location, "login.html") {
		t.Fatalf("Location = %q", location)
	}
	next := mustParseQuery(t, location).Get("next")
	if next != "/trackers?q=example" {
		t.Fatalf("next = %q, want the requested page", next)
	}
}

func mustParseQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// The server's allowlist and the frontend's route table describe the same
// thing in two languages; they have to stay in step or a page 404s while
// its nav link still points at it.
func TestServerAndFrontendRoutesAgree(t *testing.T) {
	source, err := web.FS().Open("js/router.js")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	raw, err := io.ReadAll(source)
	if err != nil {
		t.Fatal(err)
	}

	_, rest, ok := strings.Cut(string(raw), "const ROUTES = [")
	if !ok {
		t.Fatal("router.js declares no ROUTES array")
	}
	list, _, _ := strings.Cut(rest, "]")

	frontend := map[string]bool{}
	for _, part := range strings.Split(list, ",") {
		name := strings.Trim(strings.TrimSpace(part), "'\"")
		if name != "" {
			frontend[name] = true
		}
	}
	if len(frontend) == 0 {
		t.Fatalf("parsed no routes from %q", list)
	}

	for name := range frontend {
		if !appRoutes[name] {
			t.Errorf("the frontend routes %q but the server would 404 it", name)
		}
	}
	for name := range appRoutes {
		if !frontend[name] {
			t.Errorf("the server serves %q but the frontend has no such page", name)
		}
	}
}
