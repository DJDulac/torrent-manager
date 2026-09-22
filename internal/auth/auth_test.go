package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/store"
)

func newTestManager(t *testing.T) (*Manager, *store.Store) {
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

	cfg := config.Default().Security
	cfg.CookieSecure = false
	return New(st, cfg, nil), st
}

func TestPasswordHashRoundTrip(t *testing.T) {
	hash, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "correct horse battery") {
		t.Fatal("the correct password did not verify")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("a wrong password verified")
	}
	// Two hashes of the same password must differ: the salt is random.
	other, _ := HashPassword("correct horse battery")
	if other == hash {
		t.Fatal("hashes are not salted")
	}
}

func TestShortPasswordIsRejected(t *testing.T) {
	if _, err := HashPassword("short"); err != ErrWeakPassword {
		t.Fatalf("err = %v, want ErrWeakPassword", err)
	}
}

func TestVerifyRejectsMalformedHashes(t *testing.T) {
	for _, bad := range []string{"", "plaintext", "$argon2id$v=19$bad$x$y", "$bcrypt$x"} {
		if VerifyPassword(bad, "anything") {
			t.Fatalf("malformed hash %q verified", bad)
		}
	}
}

func TestLoginIssuesSessionAndCSRFCookies(t *testing.T) {
	m, _ := newTestManager(t)
	ctx := context.Background()
	if err := m.SetPassword(ctx, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	if err := m.Login(ctx, w, r, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}

	cookies := w.Result().Cookies()
	var session, csrf *http.Cookie
	for _, c := range cookies {
		switch c.Name {
		case SessionCookie:
			session = c
		case CSRFCookie:
			csrf = c
		}
	}
	if session == nil || csrf == nil {
		t.Fatalf("cookies = %+v", cookies)
	}
	if !session.HttpOnly {
		t.Fatal("the session cookie must be HttpOnly")
	}
	// The CSRF cookie is deliberately script-readable: double submit needs
	// the page to echo it back in a header.
	if csrf.HttpOnly {
		t.Fatal("the CSRF cookie must be readable by the page")
	}

	authed := httptest.NewRequest(http.MethodGet, "/api/v1/torrents", nil)
	authed.AddCookie(session)
	sess, err := m.Authenticate(ctx, authed)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if sess.Username != "admin" {
		t.Fatalf("username = %q", sess.Username)
	}
}

func TestWrongCredentialsAreRejected(t *testing.T) {
	m, _ := newTestManager(t)
	ctx := context.Background()
	if err := m.SetPassword(ctx, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ user, pass string }{
		{"admin", "wrong-password"},
		{"someone", "hunter2hunter2"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		if err := m.Login(ctx, w, r, c.user, c.pass); err != ErrBadPassword {
			t.Fatalf("%s/%s: err = %v, want ErrBadPassword", c.user, c.pass, err)
		}
	}
}

func TestLoginRateLimit(t *testing.T) {
	m, _ := newTestManager(t)
	m.cfg.LoginRateLimit = 3
	ctx := context.Background()
	if err := m.SetPassword(ctx, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}

	attempt := func(pass string) error {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		r.RemoteAddr = "10.1.2.3:5555"
		return m.Login(ctx, w, r, "admin", pass)
	}
	for range 3 {
		if err := attempt("wrong-password"); err != ErrBadPassword {
			t.Fatalf("err = %v, want ErrBadPassword", err)
		}
	}
	if err := attempt("wrong-password"); err != ErrRateLimited {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	// Even the correct password is throttled while the bucket is full.
	if err := attempt("hunter2hunter2"); err != ErrRateLimited {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
}

func TestChangingPasswordRevokesSessions(t *testing.T) {
	m, st := newTestManager(t)
	ctx := context.Background()
	if err := m.SetPassword(ctx, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	if err := m.Login(ctx, w, r, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountSessions(ctx); n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}
	if err := m.ChangePassword(ctx, "hunter2hunter2", "new-password-here"); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountSessions(ctx); n != 0 {
		t.Fatalf("sessions = %d after a password change, want 0", n)
	}
}

func TestCSRF(t *testing.T) {
	m, _ := newTestManager(t)

	safe := httptest.NewRequest(http.MethodGet, "/api/v1/torrents", nil)
	if err := m.CheckCSRF(safe); err != nil {
		t.Fatalf("GET should not need a token: %v", err)
	}

	missing := httptest.NewRequest(http.MethodPost, "/api/v1/torrents/actions", nil)
	if err := m.CheckCSRF(missing); err != ErrCSRF {
		t.Fatalf("err = %v, want ErrCSRF", err)
	}

	mismatched := httptest.NewRequest(http.MethodPost, "/api/v1/torrents/actions", nil)
	mismatched.AddCookie(&http.Cookie{Name: CSRFCookie, Value: "abc"})
	mismatched.Header.Set(CSRFHeader, "def")
	if err := m.CheckCSRF(mismatched); err != ErrCSRF {
		t.Fatalf("err = %v, want ErrCSRF", err)
	}

	good := httptest.NewRequest(http.MethodPost, "/api/v1/torrents/actions", nil)
	good.AddCookie(&http.Cookie{Name: CSRFCookie, Value: "abc"})
	good.Header.Set(CSRFHeader, "abc")
	if err := m.CheckCSRF(good); err != nil {
		t.Fatalf("matching tokens rejected: %v", err)
	}
}

// The throttle keys on the client IP, so an untrusted X-Forwarded-For must
// not be believed: it would make the limit trivially bypassable.
func TestClientIPTrustsOnlyConfiguredProxies(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.5")

	if got := ClientIP(r, nil); got != "10.0.0.5" {
		t.Fatalf("with no trusted proxies, got %q, want the peer address", got)
	}
	if got := ClientIP(r, []string{"192.168.0.0/16"}); got != "10.0.0.5" {
		t.Fatalf("untrusted peer: got %q, want the peer address", got)
	}
	if got := ClientIP(r, []string{"10.0.0.0/8"}); got != "203.0.113.9" {
		t.Fatalf("trusted peer: got %q, want the forwarded address", got)
	}
}

func TestIdleSessionExpires(t *testing.T) {
	m, st := newTestManager(t)
	ctx := context.Background()
	if err := m.SetPassword(ctx, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}
	m.cfg.SessionIdleTTL = time.Hour

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	if err := m.Login(ctx, w, r, "admin", "hunter2hunter2"); err != nil {
		t.Fatal(err)
	}
	session := w.Result().Cookies()[0]

	// Age the session rather than sleeping: idle expiry is measured in
	// whole seconds, so a real wait would have to be a real second.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE sessions SET last_used = ?`, time.Now().Add(-2*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	check := httptest.NewRequest(http.MethodGet, "/", nil)
	check.AddCookie(session)
	if _, err := m.Authenticate(ctx, check); err != ErrNoSession {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
	if n, _ := st.CountSessions(ctx); n != 0 {
		t.Fatal("the idle-expired session was not removed")
	}
}
