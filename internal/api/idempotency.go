package api

import (
	"net/http"
	"sync"
	"time"
)

// idempotencyWindow is how long a repeated request returns its original
// answer instead of acting again.
const idempotencyWindow = 10 * time.Minute

// idempotencyCache remembers the responses of requests that carried an
// Idempotency-Key. Adding the same torrent twice because a browser retried
// a slow upload is exactly the kind of accident this prevents.
//
// It is in-memory on purpose: the window is short, and a restart that
// forgets a key costs at most one duplicate attempt, which the add path
// already reports as a duplicate rather than an error.
type idempotencyCache struct {
	mu      sync.Mutex
	entries map[string]idempotentResponse
}

type idempotentResponse struct {
	status int
	body   []byte
	at     time.Time
}

func newIdempotencyCache() *idempotencyCache {
	return &idempotencyCache{entries: map[string]idempotentResponse{}}
}

func (c *idempotencyCache) get(key string) (idempotentResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Since(entry.at) > idempotencyWindow {
		return idempotentResponse{}, false
	}
	return entry, true
}

func (c *idempotencyCache) put(key string, status int, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = idempotentResponse{status: status, body: body, at: time.Now()}
	for k, v := range c.entries {
		if time.Since(v.at) > idempotencyWindow {
			delete(c.entries, k)
		}
	}
}

// capturingWriter records a response so it can be replayed.
type capturingWriter struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (w *capturingWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *capturingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body = append(w.body, b...)
	return w.ResponseWriter.Write(b)
}

// idempotent wraps a handler so a repeat of the same Idempotency-Key
// within the window replays the first answer instead of acting twice.
// Requests without the header are untouched.
func (s *Server) idempotent(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			h(w, r)
			return
		}
		// Scope by method and path so the same key on two endpoints does
		// not collide.
		key = r.Method + " " + r.URL.Path + " " + key

		if entry, ok := s.idempotency.get(key); ok {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Idempotent-Replay", "true")
			w.WriteHeader(entry.status)
			_, _ = w.Write(entry.body)
			return
		}

		rec := &capturingWriter{ResponseWriter: w}
		h(rec, r)

		// Only successful outcomes are replayable: a failure should be
		// retryable, and a validation error will fail the same way anyway.
		if rec.status < 400 {
			s.idempotency.put(key, rec.status, rec.body)
		}
	}
}
