package qbit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeServer is a minimal qBittorrent Web API, parameterised by the Web
// API version it claims. Both endpoint generations are exercised, because
// the 5.0 pause/resume → stop/start rename is the single most likely
// source of "works on my seedbox, not yours".
type fakeServer struct {
	*httptest.Server
	apiVersion string
	logins     atomic.Int64
	calls      chan string
	rejectAuth atomic.Bool
	bypassAuth atomic.Bool
	expireOnce atomic.Bool
}

func newFakeServer(t *testing.T, apiVersion string) *fakeServer {
	t.Helper()
	f := &fakeServer{apiVersion: apiVersion, calls: make(chan string, 64)}
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v2/auth/login", func(w http.ResponseWriter, r *http.Request) {
		f.logins.Add(1)
		if f.rejectAuth.Load() {
			w.Write([]byte("Fails."))
			return
		}
		if f.bypassAuth.Load() {
			// What qBittorrent does when authentication is bypassed for
			// the caller: no cookie, no body, 204.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "session"})
		w.Write([]byte("Ok."))
	})
	mux.HandleFunc("/api/v2/app/webapiVersion", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(f.apiVersion))
	})
	mux.HandleFunc("/api/v2/app/version", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("v5.0.0"))
	})
	mux.HandleFunc("/api/v2/sync/maindata", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"rid":7,"full_update":true,"torrents":{"abc":{"name":"X","size":10,"state":"stalledUP"}}}`))
	})
	mux.HandleFunc("/api/v2/torrents/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{},{}]`))
	})
	mux.HandleFunc("/api/v2/torrents/trackers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[
			{"url":"** [DHT] **","status":2,"msg":""},
			{"url":"https://announce.example.org/key/announce","status":2,"msg":"OK"}
		]`))
	})
	// Every write endpoint records the path it was called on.
	for _, path := range []string{
		"start", "stop", "pause", "resume", "recheck", "reannounce", "delete",
		"setCategory", "addTags", "removeTags", "setLocation", "setForceStart",
		"setShareLimits", "setUploadLimit", "setDownloadLimit", "setAutoManagement", "add",
	} {
		mux.HandleFunc("/api/v2/torrents/"+path, func(w http.ResponseWriter, r *http.Request) {
			if f.expireOnce.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			f.record(r)
			w.Write([]byte("Ok."))
		})
	}

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) record(r *http.Request) {
	_ = r.ParseForm()
	entry := r.URL.Path
	if hashes := r.Form.Get("hashes"); hashes != "" {
		entry += " hashes=" + hashes
	}
	select {
	case f.calls <- entry:
	default:
	}
}

func (f *fakeServer) lastCall(t *testing.T) string {
	t.Helper()
	select {
	case c := <-f.calls:
		return c
	default:
		t.Fatal("no call recorded")
		return ""
	}
}

func newTestClient(t *testing.T, f *fakeServer) *Client {
	t.Helper()
	c, err := New(Config{BaseURL: f.URL, Username: "admin", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLoginProbesVersions(t *testing.T) {
	f := newFakeServer(t, "2.11.2")
	c := newTestClient(t, f)

	if err := c.Login(context.Background()); err != nil {
		t.Fatal(err)
	}
	api, app := c.Versions()
	if api != "2.11.2" || app != "v5.0.0" {
		t.Fatalf("versions = %q/%q", api, app)
	}
}

func TestBadCredentialsAreDistinguishable(t *testing.T) {
	f := newFakeServer(t, "2.9.3")
	f.rejectAuth.Store(true)
	c := newTestClient(t, f)

	err := c.Login(context.Background())
	if err != ErrUnauthorised {
		t.Fatalf("err = %v, want ErrUnauthorised", err)
	}
}

// qBittorrent 5.0 renamed pause/resume to stop/start; the client picks the
// endpoint from the probed API version.
func TestEndpointNamesFollowAPIVersion(t *testing.T) {
	cases := []struct {
		apiVersion  string
		stop, start string
	}{
		{"2.9.3", "/api/v2/torrents/pause", "/api/v2/torrents/resume"},
		{"2.11.0", "/api/v2/torrents/stop", "/api/v2/torrents/start"},
	}
	for _, tc := range cases {
		t.Run(tc.apiVersion, func(t *testing.T) {
			f := newFakeServer(t, tc.apiVersion)
			c := newTestClient(t, f)
			ctx := context.Background()

			if err := c.Stop(ctx, []string{"abc", "def"}); err != nil {
				t.Fatal(err)
			}
			got := f.lastCall(t)
			if !strings.HasPrefix(got, tc.stop) {
				t.Fatalf("stop hit %q, want %q", got, tc.stop)
			}
			// Batches travel as one pipe-separated call, not one per hash.
			if !strings.Contains(got, "hashes=abc|def") {
				t.Fatalf("expected a batched hash list, got %q", got)
			}

			if err := c.Start(ctx, []string{"abc"}); err != nil {
				t.Fatal(err)
			}
			if got := f.lastCall(t); !strings.HasPrefix(got, tc.start) {
				t.Fatalf("start hit %q, want %q", got, tc.start)
			}
		})
	}
}

func TestSessionExpiryTriggersOneRetry(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	c := newTestClient(t, f)
	ctx := context.Background()

	if err := c.Recheck(ctx, []string{"abc"}); err != nil {
		t.Fatal(err)
	}
	f.lastCall(t)
	before := f.logins.Load()

	// The next write gets one 403, as a expired session would produce.
	f.expireOnce.Store(true)
	if err := c.Recheck(ctx, []string{"abc"}); err != nil {
		t.Fatalf("expected a transparent retry, got %v", err)
	}
	if f.logins.Load() != before+1 {
		t.Fatalf("logins = %d, want exactly one re-authentication", f.logins.Load()-before)
	}
}

func TestSyncMainDataDecodes(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	c := newTestClient(t, f)

	md, err := c.SyncMainData(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !md.FullUpdate || md.RID != 7 || len(md.Torrents) != 1 {
		t.Fatalf("maindata = %+v", md)
	}
}

// DHT, PeX and LSD are not trackers and must not pollute attribution.
func TestTrackersFilterPseudoEntries(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	c := newTestClient(t, f)

	list, err := c.Trackers(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("got %d trackers, want 1 after filtering: %+v", len(list), list)
	}
	if !strings.Contains(list[0].URL, "announce.example.org") {
		t.Fatalf("unexpected tracker %+v", list[0])
	}
}

func TestSetLimitsOnlySendsWhatIsSet(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	c := newTestClient(t, f)

	up := int64(1024)
	if err := c.SetLimits(context.Background(), []string{"abc"}, Limits{UploadBytes: &up}); err != nil {
		t.Fatal(err)
	}
	if got := f.lastCall(t); !strings.HasPrefix(got, "/api/v2/torrents/setUploadLimit") {
		t.Fatalf("hit %q, want setUploadLimit", got)
	}
	select {
	case extra := <-f.calls:
		t.Fatalf("unset limits produced an extra call: %s", extra)
	default:
	}
}

func TestAddRejectsEmptyRequest(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	c := newTestClient(t, f)
	if err := c.Add(context.Background(), AddOptions{}); err == nil {
		t.Fatal("expected an empty add to be rejected before any request")
	}
}

// A seedbox or localhost setup with "bypass authentication for clients on
// this subnet" answers /auth/login with an empty 204. That is a live
// session, not a failure.
func TestLoginAcceptsBypassedAuthentication(t *testing.T) {
	f := newFakeServer(t, "2.11.0")
	f.bypassAuth.Store(true)
	c := newTestClient(t, f)

	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("login with bypassed auth failed: %v", err)
	}
	api, _ := c.Versions()
	if api != "2.11.0" {
		t.Fatalf("version probe did not run: api = %q", api)
	}
	// And the session must actually be usable.
	if _, err := c.SyncMainData(context.Background(), 0); err != nil {
		t.Fatalf("sync after a bypassed login: %v", err)
	}
}

func TestAnySuccessStatusIsAccepted(t *testing.T) {
	// Some deployments answer write endpoints with 204 rather than 200.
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
	mux.HandleFunc("/api/v2/torrents/recheck", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Username: "admin", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Recheck(context.Background(), []string{"abc"}); err != nil {
		t.Fatalf("a 204 response was treated as a failure: %v", err)
	}
}
