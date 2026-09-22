// Package auth implements the single built-in account: argon2id password
// hashing, cookie sessions, CSRF and login throttling.
//
// This is a lock on the door, not defence in depth. The documentation says
// so plainly, and so does the startup log when the service binds a
// non-loopback address without TLS.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/store"
)

// Cookie names.
const (
	SessionCookie = "tm_session"
	CSRFCookie    = "tm_csrf"
	CSRFHeader    = "X-CSRF-Token"
)

// Errors callers map to status codes.
var (
	ErrNoSession    = errors.New("not authenticated")
	ErrBadPassword  = errors.New("invalid username or password")
	ErrNoUser       = errors.New("no account configured")
	ErrRateLimited  = errors.New("too many failed attempts")
	ErrCSRF         = errors.New("csrf token missing or mismatched")
	ErrWeakPassword = errors.New("password must be at least 8 characters")
)

// argon2id parameters. 64 MiB is a deliberate cost: this hash is computed
// at most once per login, and a leaked database should be expensive to
// attack offline.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
)

// Manager owns authentication state.
type Manager struct {
	store          *store.Store
	cfg            config.Security
	trustedProxies []string

	mu       sync.Mutex
	attempts map[string]*bucket
}

type bucket struct {
	count int
	reset time.Time
}

// New returns a manager. trustedProxies comes from the server section of
// the config: the login throttle keys on the client IP, so whether
// X-Forwarded-For is believed is a security decision, not a detail.
func New(st *store.Store, cfg config.Security, trustedProxies []string) *Manager {
	return &Manager{
		store:          st,
		cfg:            cfg,
		trustedProxies: trustedProxies,
		attempts:       map[string]*bucket{},
	}
}

// ── Password hashing ─────────────────────────────────────────────────────

// HashPassword returns an encoded argon2id hash.
func HashPassword(password string) (string, error) {
	if len([]rune(password)) < 8 {
		return "", ErrWeakPassword
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks a password against an encoded hash, using the
// parameters recorded in the hash so old hashes keep verifying after the
// cost is raised.
func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return false
	}
	var memory uint32
	var iterations uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, iterations, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ── Accounts ─────────────────────────────────────────────────────────────

// SetPassword creates or replaces the account and ends every session:
// changing the password must log out anyone holding an old one.
func (m *Manager) SetPassword(ctx context.Context, username, password string) error {
	if strings.TrimSpace(username) == "" {
		return errors.New("username must not be empty")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	if err := m.store.SetUser(ctx, username, hash); err != nil {
		return err
	}
	if _, err := m.store.DeleteAllSessions(ctx); err != nil {
		return err
	}
	return nil
}

// ChangePassword verifies the current password first.
func (m *Manager) ChangePassword(ctx context.Context, current, next string) error {
	u, err := m.store.GetUser(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNoUser
	}
	if err != nil {
		return err
	}
	if !VerifyPassword(u.PasswordHash, current) {
		metrics.AuthFailures.Inc()
		return ErrBadPassword
	}
	return m.SetPassword(ctx, u.Username, next)
}

// ── Login ────────────────────────────────────────────────────────────────

// Login verifies credentials and issues a session cookie.
func (m *Manager) Login(ctx context.Context, w http.ResponseWriter, r *http.Request, username, password string) error {
	ip := ClientIP(r, m.trustedProxies)
	if !m.allow(ip) {
		return ErrRateLimited
	}

	u, err := m.store.GetUser(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNoUser
	}
	if err != nil {
		return err
	}
	// Verify the hash even when the username is wrong, so a wrong username
	// and a wrong password take the same time.
	ok := VerifyPassword(u.PasswordHash, password)
	if subtle.ConstantTimeCompare([]byte(u.Username), []byte(username)) != 1 {
		ok = false
	}
	if !ok {
		m.fail(ip)
		metrics.AuthFailures.Inc()
		return ErrBadPassword
	}
	m.reset(ip)

	token, err := newToken()
	if err != nil {
		return err
	}
	ttl := m.cfg.SessionTTL
	if ttl <= 0 {
		ttl = 720 * time.Hour
	}
	if err := m.store.CreateSession(ctx, hashToken(token), ttl, r.UserAgent(), ip); err != nil {
		return err
	}

	m.setCookie(w, SessionCookie, token, ttl, true)
	csrf, err := newToken()
	if err != nil {
		return err
	}
	// The CSRF cookie is deliberately readable by scripts: the double
	// submit pattern needs the page to echo it back in a header.
	m.setCookie(w, CSRFCookie, csrf, ttl, false)
	return nil
}

// Logout ends the current session.
func (m *Manager) Logout(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(SessionCookie); err == nil {
		if err := m.store.DeleteSession(ctx, hashToken(c.Value)); err != nil {
			return err
		}
	}
	m.clearCookie(w, SessionCookie)
	m.clearCookie(w, CSRFCookie)
	return nil
}

// Session describes the live session, for GET /auth/session.
type Session struct {
	Username  string `json:"username"`
	ExpiresAt int64  `json:"expires_at"`
}

// Authenticate validates the session cookie.
func (m *Manager) Authenticate(ctx context.Context, r *http.Request) (Session, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return Session{}, ErrNoSession
	}
	sess, err := m.store.TouchSession(ctx, hashToken(c.Value), m.cfg.SessionIdleTTL)
	if errors.Is(err, store.ErrNotFound) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	u, err := m.store.GetUser(ctx)
	if err != nil {
		return Session{}, ErrNoSession
	}
	return Session{Username: u.Username, ExpiresAt: sess.ExpiresAt}, nil
}

// CheckCSRF enforces the double-submit token on mutating requests.
func (m *Manager) CheckCSRF(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	cookie, err := r.Cookie(CSRFCookie)
	if err != nil || cookie.Value == "" {
		return ErrCSRF
	}
	header := r.Header.Get(CSRFHeader)
	if header == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(header)) != 1 {
		return ErrCSRF
	}
	return nil
}

// ── Cookies ──────────────────────────────────────────────────────────────

func (m *Manager) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration, httpOnly bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Expires:  time.Now().Add(ttl),
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: httpOnly,
		Secure:   m.cfg.CookieSecure,
		SameSite: sameSite(m.cfg.CookieSameSite),
	})
}

func (m *Manager) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: name == SessionCookie,
		Secure:   m.cfg.CookieSecure,
		SameSite: sameSite(m.cfg.CookieSameSite),
	})
}

func sameSite(s string) http.SameSite {
	switch strings.ToLower(s) {
	case "strict":
		return http.SameSiteStrictMode
	case "none":
		return http.SameSiteNoneMode
	default:
		return http.SameSiteLaxMode
	}
}

// ── Rate limiting ────────────────────────────────────────────────────────

const rateWindow = 15 * time.Minute

func (m *Manager) allow(ip string) bool {
	limit := m.cfg.LoginRateLimit
	if limit <= 0 {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	b, ok := m.attempts[ip]
	if !ok || time.Now().After(b.reset) {
		return true
	}
	return b.count < limit
}

func (m *Manager) fail(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	b, ok := m.attempts[ip]
	if !ok || time.Now().After(b.reset) {
		m.attempts[ip] = &bucket{count: 1, reset: time.Now().Add(rateWindow)}
		return
	}
	b.count++
	// Opportunistic cleanup: this map is only written on failure, so it
	// never grows large enough to need anything cleverer.
	for k, v := range m.attempts {
		if time.Now().After(v.reset) {
			delete(m.attempts, k)
		}
	}
}

func (m *Manager) reset(ip string) {
	m.mu.Lock()
	delete(m.attempts, ip)
	m.mu.Unlock()
}

// ClientIP resolves the caller's address. X-Forwarded-For is believed only
// when the immediate peer is a trusted proxy: the login throttle keys on
// this, and an untrusted header makes it trivially bypassable.
func ClientIP(r *http.Request, trustedProxies []string) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if len(trustedProxies) == 0 {
		return host
	}
	peer := net.ParseIP(host)
	trusted := false
	for _, cidr := range trustedProxies {
		_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil || network == nil {
			continue
		}
		if peer != nil && network.Contains(peer) {
			trusted = true
			break
		}
	}
	if !trusted {
		return host
	}
	fwd := r.Header.Get("X-Forwarded-For")
	if fwd == "" {
		return host
	}
	first, _, _ := strings.Cut(fwd, ",")
	if ip := strings.TrimSpace(first); ip != "" {
		return ip
	}
	return host
}

// ── Tokens ───────────────────────────────────────────────────────────────

func newToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// hashToken is what reaches the database: a leaked table must not hand out
// live sessions.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
