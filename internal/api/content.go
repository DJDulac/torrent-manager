package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

// parseGroupFilter reads the group listing's query parameters.
func parseGroupFilter(r *http.Request) (store.GroupFilter, error) {
	q := r.URL.Query()
	f := store.GroupFilter{
		Query:   strings.TrimSpace(q.Get("q")),
		Tracker: q.Get("tracker"),
		Cursor:  q.Get("cursor"),
	}
	missing, err := optBool(q, "missing")
	if err != nil {
		return f, err
	}
	f.MissingOnly = missing != nil && *missing

	if raw := q.Get("min_hashes"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return f, fmt.Errorf("%w: min_hashes must be a positive number", action.ErrValidation)
		}
		f.MinHashes = n
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return f, fmt.Errorf("%w: limit must be a positive number", action.ErrValidation)
		}
		f.Limit = n
	}
	return f, nil
}

func (s *Server) handleListContentGroups(w http.ResponseWriter, r *http.Request) {
	f, err := parseGroupFilter(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	page, err := s.Store.ContentGroups(r.Context(), f)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if page.Items == nil {
		page.Items = []model.ContentGroup{}
	}
	s.ok(w, r, http.StatusOK, page)
}

func (s *Server) handleGetContentGroup(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "" {
		s.failErr(w, r, fmt.Errorf("%w: a group key is required", action.ErrValidation))
		return
	}
	group, err := s.Store.ContentGroup(r.Context(), key)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if group.Torrents == nil {
		group.Torrents = []model.ContentMember{}
	}
	if group.Related == nil {
		group.Related = []model.ContentMember{}
	}
	s.ok(w, r, http.StatusOK, group)
}

// scanStatus is the progress the UI banner and the CLI both read.
type scanStatus struct {
	store.ScanProgress

	Enabled bool `json:"enabled"`
	// ETASeconds is what an operator actually wants to know: how long the
	// remaining work takes at the configured cadence.
	ETASeconds int64 `json:"eta_seconds"`
	// CursorPrefix rather than the cursor: the full value is an infohash,
	// and there is no reason to hand one out.
	CursorPrefix string `json:"cursor_prefix,omitempty"`
}

func (s *Server) scanStatus(r *http.Request) (scanStatus, error) {
	progress, err := s.Store.ScanProgress(r.Context())
	if err != nil {
		return scanStatus{}, err
	}
	out := scanStatus{ScanProgress: progress, Enabled: s.Config.Content.Enabled}

	if len(progress.Cursor) >= 2 {
		out.CursorPrefix = progress.Cursor[:2]
	}
	if rate := s.scanRate(); rate > 0 && progress.Pending > 0 {
		out.ETASeconds = int64(float64(progress.Pending) / rate)
	}
	return out, nil
}

// scanRate is the configured throughput in torrents per second.
func (s *Server) scanRate() float64 {
	interval := s.Config.Content.Interval.Seconds()
	if interval <= 0 || s.Config.Content.Batch <= 0 {
		return 0
	}
	return float64(s.Config.Content.Batch) / interval
}

func (s *Server) handleContentScanStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.scanStatus(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, status)
}

func (s *Server) handlePauseContentScan(w http.ResponseWriter, r *http.Request) {
	s.setScanPaused(w, r, true)
}

func (s *Server) handleResumeContentScan(w http.ResponseWriter, r *http.Request) {
	s.setScanPaused(w, r, false)
}

func (s *Server) setScanPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	if err := s.Store.SetScanPaused(r.Context(), paused); err != nil {
		s.failErr(w, r, err)
		return
	}
	if !paused && s.Content != nil {
		// Resume immediately rather than at the next idle tick.
		s.Content.Trigger()
	}
	s.Log.Info().Bool("paused", paused).Msg("content scan pause changed")

	status, err := s.scanStatus(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, status)
}

// handleRescanContent puts torrents back in the scan queue, for when a
// key algorithm changes or an export failed for a reason now fixed.
func (s *Server) handleRescanContent(w http.ResponseWriter, r *http.Request) {
	body, err := decode[struct {
		Targets []model.TorrentRef `json:"targets"`
		All     bool               `json:"all"`
	}](r, 1<<20)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if !body.All && len(body.Targets) == 0 {
		s.failErr(w, r, fmt.Errorf("%w: pass targets or all", action.ErrValidation))
		return
	}

	var hashes []string
	if !body.All {
		for _, ref := range body.Targets {
			hashes = append(hashes, strings.ToLower(strings.TrimSpace(ref.Hash)))
		}
	}
	n, err := s.Store.RearmContent(r.Context(), hashes)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if s.Content != nil {
		s.Content.Trigger()
	}
	s.ok(w, r, http.StatusOK, map[string]any{"rearmed": n})
}
