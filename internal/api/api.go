// Package api serves the JSON API and the embedded frontend. Handlers
// perform no I/O against instances directly: every write goes through
// package action, so validation and audit cannot be bypassed.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/auth"
	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/content"
	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/poller"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
	"github.com/sblah/torrent-manager/internal/upload"
	"github.com/sblah/torrent-manager/web"
)

// Deps is everything the HTTP layer needs. Passed as a struct because the
// alternative is a twelve-argument constructor.
type Deps struct {
	Store   *store.Store
	Actions *action.Dispatcher
	Indexer *indexer.Service
	Auth    *auth.Manager
	Hub     *sse.Hub
	Pollers *poller.Pool
	Risk    *poller.RiskRunner
	Content *content.Scanner
	Upload  *upload.Service
	Clients *qbit.Pool
	Config  config.Config
	Log     zerolog.Logger
	Version string
	Commit  string
	// Started is when the process began serving, for the uptime the
	// dashboard reports.
	Started time.Time
}

// Server routes requests.
type Server struct {
	Deps
	handler     http.Handler
	idempotency *idempotencyCache
}

// New builds the router.
func New(d Deps) *Server {
	s := &Server{Deps: d, idempotency: newIdempotencyCache()}
	s.Log = d.Log.With().Str("component", "api").Logger()

	mux := http.NewServeMux()
	s.routes(mux)

	var h http.Handler = mux
	h = s.withRequestLogging(h)
	if base := strings.TrimSuffix(d.Config.Server.BasePath, "/"); base != "" {
		// Serve under a subpath when reverse-proxied there.
		outer := http.NewServeMux()
		outer.Handle(base+"/", http.StripPrefix(base, h))
		h = outer
	}
	s.handler = h
	return s
}

// Handler returns the configured handler.
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) routes(mux *http.ServeMux) {
	// Unauthenticated: liveness and the login form's own endpoints.
	mux.HandleFunc("GET /api/v1/healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/v1/readyz", s.handleReadyz)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/v1/auth/session", s.handleSession)
	mux.HandleFunc("GET /api/v1/auth/status", s.handleAuthStatus)

	// Authenticated.
	get := func(pattern string, h http.HandlerFunc) {
		mux.Handle("GET "+pattern, s.authed(h))
	}
	write := func(method, pattern string, h http.HandlerFunc) {
		mux.Handle(method+" "+pattern, s.authed(s.csrf(h)))
	}

	get("/api/v1/torrents", s.handleListTorrents)
	get("/api/v1/torrents/{instance}/{hash}", s.handleGetTorrent)
	get("/api/v1/torrents/{instance}/{hash}/history", s.handleTorrentHistory)
	get("/api/v1/torrents/{instance}/{hash}/peers", s.handleTorrentPeers)
	get("/api/v1/torrents/{instance}/{hash}/files", s.handleTorrentFiles)
	write(http.MethodPut, "/api/v1/torrents/{instance}/{hash}/note", s.handleSetNote)
	// Adds and actions honour Idempotency-Key: a browser retrying a slow
	// upload must not add the torrent twice.
	write(http.MethodPost, "/api/v1/torrents", s.idempotent(s.handleAddTorrents))
	write(http.MethodPost, "/api/v1/torrents/actions", s.idempotent(s.handleAction))
	write(http.MethodPost, "/api/v1/torrents/preflight", s.handlePreflight)

	get("/api/v1/instances", s.handleListInstances)
	write(http.MethodPost, "/api/v1/instances", s.handleCreateInstance)
	write(http.MethodPut, "/api/v1/instances/{id}", s.handleUpdateInstance)
	write(http.MethodDelete, "/api/v1/instances/{id}", s.handleDeleteInstance)
	write(http.MethodPost, "/api/v1/instances/{id}/test", s.handleTestInstance)
	get("/api/v1/instances/{id}/preferences", s.handleInstancePreferences)

	get("/api/v1/trackers", s.handleListTrackers)
	write(http.MethodPost, "/api/v1/trackers", s.handleCreateTracker)
	write(http.MethodPut, "/api/v1/trackers/{slug}", s.handleUpdateTracker)
	write(http.MethodDelete, "/api/v1/trackers/{slug}", s.handleDeleteTracker)
	write(http.MethodPut, "/api/v1/trackers/{slug}/policy", s.handleSetPolicy)
	get("/api/v1/trackers/{slug}/categories", s.handleTrackerCategories)
	get("/api/v1/trackers/unattributed", s.handleUnattributedHosts)
	get("/api/v1/trackers/{slug}/usage", s.handleTrackerUsage)

	get("/api/v1/content/groups", s.handleListContentGroups)
	get("/api/v1/content/groups/{key}", s.handleGetContentGroup)
	get("/api/v1/content/scan", s.handleContentScanStatus)
	write(http.MethodPost, "/api/v1/content/scan/pause", s.handlePauseContentScan)
	write(http.MethodPost, "/api/v1/content/scan/resume", s.handleResumeContentScan)
	write(http.MethodPost, "/api/v1/content/rescan", s.handleRescanContent)

	get("/api/v1/content/groups/{key}/draft", s.handleGetDraft)
	write(http.MethodPut, "/api/v1/content/groups/{key}/draft", s.handleSaveDraft)
	write(http.MethodPost, "/api/v1/content/groups/{key}/prepare", s.handlePrepareUpload)
	get("/api/v1/content/groups/{key}/torrent", s.handlePrepareTorrent)

	get("/api/v1/trackers/{slug}/upload", s.handleGetUploadTemplate)
	write(http.MethodPut, "/api/v1/trackers/{slug}/upload", s.handleSetUploadTemplate)
	write(http.MethodDelete, "/api/v1/trackers/{slug}/upload/announce", s.handleClearUploadAnnounce)

	get("/api/v1/prowlarr", s.handleGetProwlarr)
	write(http.MethodPut, "/api/v1/prowlarr", s.handleSetProwlarr)
	write(http.MethodDelete, "/api/v1/prowlarr", s.handleDeleteProwlarr)
	write(http.MethodPost, "/api/v1/prowlarr/sync", s.handleProwlarrSync)
	get("/api/v1/search", s.handleSearch)

	get("/api/v1/overview", s.handleOverview)
	get("/api/v1/stats", s.handleStats)
	get("/api/v1/audit", s.handleAudit)
	write(http.MethodPost, "/api/v1/auth/password", s.handleChangePassword)

	mux.Handle("GET /api/v1/events", s.authed(s.handleEvents))

	if s.Config.Metrics.Enabled && s.Config.Metrics.Listen == "" {
		h := promhttp.Handler()
		if s.Config.Metrics.RequireAuth {
			h = s.authed(h.ServeHTTP)
		}
		mux.Handle("GET "+s.Config.Metrics.Path, h)
	}

	mux.Handle("GET /", s.staticHandler())
}

// ── Static assets ────────────────────────────────────────────────────────

// appRoutes are the paths the single-page application owns. Each is a real
// URL: /overview, /trackers, /content/<key>. The server serves the same
// document for all of them and the browser routes from there.
//
// It is an allowlist rather than a catch-all fallback on purpose. Serving
// the app for *any* unmatched path means a typo renders a working-looking
// page instead of a 404, and a mistyped asset returns HTML with a 200,
// which is a confusing way to discover a broken deploy.
//
// A test keeps this list in step with the frontend's own.
var appRoutes = map[string]bool{
	"overview": true,
	"torrents": true,
	"trackers": true,
	"content":  true,
	"search":   true,
	"settings": true,
}

func (s *Server) staticHandler() http.Handler {
	assets := web.FS()
	fileServer := http.FileServer(http.FS(assets))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(path.Clean("/"+strings.TrimPrefix(r.URL.Path, "/")), "/")

		// The login page must work without a session, and without
		// JavaScript: a broken script must not lock the operator out of a
		// service they are trying to debug.
		if clean == "login.html" || clean == "login" {
			serveFile(w, r, assets, "login.html")
			return
		}

		// A real file wins, so an asset never gets the application shell.
		if clean != "" && clean != "index.html" {
			if info, err := fs.Stat(assets, clean); err == nil && !info.IsDir() {
				// Nothing is content-hashed, so assets are revalidated rather
				// than cached hard: a redeploy must not serve stale JavaScript.
				w.Header().Set("Cache-Control", "no-cache")
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		if !s.isAppRoute(clean) {
			http.NotFound(w, r)
			return
		}
		if _, err := s.Auth.Authenticate(r.Context(), r); err != nil {
			// Carry where they were going, so signing in lands them there
			// rather than dumping them on the dashboard.
			target := s.path("/login.html")
			if next := r.URL.RequestURI(); next != "" {
				target += "?next=" + url.QueryEscape(next)
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		serveFile(w, r, assets, "index.html")
	})
}

// isAppRoute reports whether a cleaned path belongs to the application
// shell: the root, or a known page with an optional resource under it.
func (s *Server) isAppRoute(clean string) bool {
	if clean == "" || clean == "index.html" {
		return true
	}
	first, _, _ := strings.Cut(clean, "/")
	return appRoutes[first]
}

func serveFile(w http.ResponseWriter, r *http.Request, assets fs.FS, name string) {
	f, err := assets.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "cannot stat asset", http.StatusInternalServerError)
		return
	}
	rs, ok := f.(interface {
		Read([]byte) (int, error)
		Seek(int64, int) (int64, error)
	})
	if !ok {
		http.Error(w, "asset is not seekable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, st.ModTime(), rs)
}

// path prefixes a URL with the configured base path.
func (s *Server) path(p string) string {
	base := strings.TrimSuffix(s.Config.Server.BasePath, "/")
	return base + p
}

// ── Middleware ───────────────────────────────────────────────────────────

// authed rejects unauthenticated requests.
func (s *Server) authed(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.Auth.Authenticate(r.Context(), r); err != nil {
			s.fail(w, r, http.StatusUnauthorized, "unauthenticated", "sign in to continue", nil)
			return
		}
		h(w, r)
	})
}

// csrf enforces the double-submit token on mutating requests.
func (s *Server) csrf(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.Auth.CheckCSRF(r); err != nil {
			s.fail(w, r, http.StatusForbidden, "csrf", "missing or mismatched CSRF token", nil)
			return
		}
		h(w, r)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusRecorder) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// Flush forwards to the underlying writer, which the SSE handler needs.
func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// withRequestLogging logs one line per request and records metrics. The
// route *pattern* is labelled, never the raw path: a path carrying an
// infohash would explode metric cardinality.
func (s *Server) withRequestLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := requestID()
		w.Header().Set("X-Request-Id", id)

		rec := &statusRecorder{ResponseWriter: w}
		ctx := withRequestID(r.Context(), id)
		next.ServeHTTP(rec, r.WithContext(ctx))

		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		route := r.Pattern
		if route == "" {
			route = "static"
		}
		dur := time.Since(start)
		metrics.HTTPRequests.WithLabelValues(route, r.Method, strconv.Itoa(rec.status)).Inc()
		metrics.HTTPDuration.WithLabelValues(route, r.Method).Observe(dur.Seconds())

		level := s.Log.Info()
		switch {
		case rec.status >= 500:
			level = s.Log.Error()
		case rec.status >= 400:
			level = s.Log.Warn()
		case strings.HasSuffix(route, "/events"), route == "static":
			level = s.Log.Debug()
		}
		level.
			Str("request_id", id).
			Str("method", r.Method).
			Str("route", route).
			Int("status", rec.status).
			Int("bytes", rec.bytes).
			Dur("duration", dur).
			Msg("request")
	})
}

// ── Responses ────────────────────────────────────────────────────────────

type errorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

func (s *Server) ok(w http.ResponseWriter, r *http.Request, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.Log.Warn().Err(err).Str("request_id", requestIDFrom(r.Context())).
			Msg("writing response")
	}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, code, msg string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	if id := requestIDFrom(r.Context()); id != "" {
		details["request_id"] = id
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorEnvelope{Error: errorBody{
		Code: code, Message: msg, Details: details,
	}})
}

// failErr maps a domain error onto the documented code and status.
func (s *Server) failErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.fail(w, r, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, store.ErrDuplicate):
		s.fail(w, r, http.StatusConflict, "duplicate", err.Error(), nil)
	case errors.Is(err, action.ErrConfirmationRequired):
		s.fail(w, r, http.StatusUnprocessableEntity, "confirmation_required", err.Error(), nil)
	case errors.Is(err, action.ErrPathNotAllowed):
		s.fail(w, r, http.StatusUnprocessableEntity, "path_not_allowed", err.Error(), nil)
	case errors.Is(err, action.ErrValidation), errors.Is(err, action.ErrUnknownAction):
		s.fail(w, r, http.StatusUnprocessableEntity, "validation", err.Error(), nil)
	case errors.Is(err, indexer.ErrNotConfigured):
		s.fail(w, r, http.StatusServiceUnavailable, "prowlarr_not_configured", err.Error(), nil)
	case errors.Is(err, qbit.ErrUnauthorised), errors.Is(err, qbit.ErrBanned):
		s.fail(w, r, http.StatusBadGateway, "instance_unauthorised", err.Error(), nil)
	case errors.Is(err, auth.ErrRateLimited):
		s.fail(w, r, http.StatusTooManyRequests, "rate_limited", err.Error(), nil)
	case errors.Is(err, auth.ErrBadPassword), errors.Is(err, auth.ErrNoUser):
		s.fail(w, r, http.StatusUnauthorized, "unauthenticated", err.Error(), nil)
	case errors.Is(err, auth.ErrWeakPassword):
		s.fail(w, r, http.StatusUnprocessableEntity, "validation", err.Error(), nil)
	default:
		id := requestIDFrom(r.Context())
		s.Log.Error().Err(err).Str("request_id", id).Msg("request failed")
		s.fail(w, r, http.StatusInternalServerError, "internal",
			fmt.Sprintf("internal error (request %s)", id), nil)
	}
}

// decode reads a JSON body, rejecting unknown fields so a typo in a
// client is an error rather than a silently ignored option.
func decode[T any](r *http.Request, limit int64) (T, error) {
	var out T
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: %v", action.ErrValidation, err)
	}
	return out, nil
}
