package api

import (
	"net/http"

	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/sse"
)

// handleEvents streams changes. The browser declares its subscription with
// the same query parameters as GET /torrents, so watching one tracker's
// 200 torrents does not stream all 100k.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	filter, err := parseFilter(r.URL.Query())
	if err != nil {
		s.failErr(w, r, err)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.fail(w, r, http.StatusInternalServerError, "internal",
			"streaming is not supported by this server", nil)
		return
	}

	// Last-Event-ID is set automatically by EventSource on reconnect; the
	// query parameter is for a first connection that already knows its
	// revision from the initial page fetch.
	lastID := sse.ParseLastEventID(r.Header.Get("Last-Event-ID"))
	if lastID == 0 {
		if rev, err := optInt(r.URL.Query(), "revision"); err == nil && rev != nil {
			lastID = *rev
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	// Defeats response buffering in nginx, which would otherwise hold
	// events until the connection closed.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	client := s.Hub.Subscribe(filter, lastID)
	defer client.Close()

	metrics.SSEClients.Set(float64(s.Hub.Clients()))
	defer func() { metrics.SSEClients.Set(float64(s.Hub.Clients())) }()

	s.Log.Debug().Str("request_id", requestIDFrom(r.Context())).
		Int64("last_event_id", lastID).Msg("sse client connected")

	for {
		select {
		case <-r.Context().Done():
			return
		case frame, open := <-client.Events():
			if !open {
				return
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
