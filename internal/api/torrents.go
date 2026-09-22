package api

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
)

// maxUpload bounds a single add request. Torrent files are small; this is
// generous enough for a batch and small enough not to be a memory hazard.
const maxUpload = 64 << 20

type torrentListResponse struct {
	Items      []model.Torrent `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
	Total      int64           `json:"total"`
	Revision   int64           `json:"revision"`
}

func (s *Server) handleListTorrents(w http.ResponseWriter, r *http.Request) {
	f, err := parseFilter(r.URL.Query())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	page, err := s.Store.QueryTorrents(r.Context(), f)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if page.Items == nil {
		page.Items = []model.Torrent{}
	}
	s.ok(w, r, http.StatusOK, torrentListResponse{
		Items:      page.Items,
		NextCursor: page.NextCursor,
		Total:      page.Total,
		Revision:   page.Revision,
	})
}

type torrentDetail struct {
	model.Torrent
	Trackers []model.TorrentTracker `json:"trackers"`
	AlsoOn   []int64                `json:"also_on,omitempty"`
}

func (s *Server) handleGetTorrent(w http.ResponseWriter, r *http.Request) {
	ref, err := pathRef(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	t, err := s.Store.GetTorrent(r.Context(), ref)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	trackers, err := s.Store.TorrentTrackers(r.Context(), ref)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	// Announce URLs carry the tracker passkey: leaking one in a screenshot
	// is enough to get an account banned, so only the host leaves here.
	for i := range trackers {
		trackers[i].URL = maskAnnounce(trackers[i].URL)
	}
	also, err := s.Store.CrossSeedInstances(r.Context(), ref.Hash)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, torrentDetail{Torrent: t, Trackers: trackers, AlsoOn: also})
}

// maskAnnounce keeps an announce URL recognisable while removing the
// passkey embedded in its path or query.
func maskAnnounce(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return "<redacted>"
	}
	host, _, _ := strings.Cut(rest, "/")
	return scheme + "://" + host + "/<passkey>/announce"
}

func (s *Server) handleTorrentHistory(w http.ResponseWriter, r *http.Request) {
	ref, err := pathRef(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	since, err := rangeSince(r.URL.Query().Get("range"), time.Now().Unix())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	samples, err := s.Store.Samples(r.Context(), ref, since)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if samples == nil {
		samples = []model.Sample{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"samples": samples})
}

// handleTorrentPeers is a live passthrough; peer lists are never cached.
func (s *Server) handleTorrentPeers(w http.ResponseWriter, r *http.Request) {
	s.passthrough(w, r, func(c *qbit.Client, hash string) (any, error) {
		return c.Peers(r.Context(), hash)
	})
}

func (s *Server) handleTorrentFiles(w http.ResponseWriter, r *http.Request) {
	s.passthrough(w, r, func(c *qbit.Client, hash string) (any, error) {
		return c.Files(r.Context(), hash)
	})
}

// passthrough forwards a read straight to the owning instance.
func (s *Server) passthrough(w http.ResponseWriter, r *http.Request, fn func(*qbit.Client, string) (any, error)) {
	ref, err := pathRef(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	in, err := s.Store.GetInstance(r.Context(), ref.Instance)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	client, err := s.Clients.Get(in.ID, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       s.Config.Poll.Timeout,
	})
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	out, err := fn(client, ref.Hash)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", err.Error(),
			map[string]any{"instance": in.ID})
		return
	}
	s.ok(w, r, http.StatusOK, out)
}

func (s *Server) handleSetNote(w http.ResponseWriter, r *http.Request) {
	ref, err := pathRef(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	body, err := decode[struct {
		Body string `json:"body"`
	}](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if err := s.Store.SetNote(r.Context(), ref, body.Body); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]string{"status": "saved"})
}

// handleAction is the one endpoint for every write but add, discriminated
// by the action name, so batching across instances has one code path.
func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	req, err := decode[action.Request](r, 1<<20)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	req.Actor = "ui"
	for i := range req.Targets {
		req.Targets[i].Hash = strings.ToLower(strings.TrimSpace(req.Targets[i].Hash))
	}

	res, err := s.Actions.Do(r.Context(), req)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	// A partial failure is a 207, not a 500: the user needs to know which
	// half happened.
	status := http.StatusOK
	switch {
	case res.Partial():
		status = http.StatusMultiStatus
	case len(res.Failed) > 0:
		status = http.StatusBadGateway
	}
	s.ok(w, r, status, res)
}

// handlePreflight describes what an action is about to affect, so the
// confirmation dialog can name the blast radius.
func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	req, err := decode[struct {
		Targets []model.TorrentRef `json:"targets"`
	}](r, 1<<20)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	pf, err := s.Actions.Inspect(r.Context(), req.Targets)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, pf)
}

// handleAddTorrents accepts multipart/form-data so files and options
// travel together.
func (s *Server) handleAddTorrents(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, "validation",
			"expected multipart/form-data: "+err.Error(), nil)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	instance, err := strconv.ParseInt(r.FormValue("instance"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusUnprocessableEntity, "validation",
			"instance is required and must be a number", nil)
		return
	}

	req := action.AddRequest{
		Instance:     instance,
		Magnets:      formValues(r, "magnet"),
		ReleaseGUIDs: formValues(r, "release_guid"),
		Category:     r.FormValue("category"),
		Tags:         splitCSV(r.FormValue("tags")),
		SavePath:     r.FormValue("save_path"),
		Paused:       formBool(r, "paused"),
		SkipChecking: formBool(r, "skip_checking"),
		SequentialDL: formBool(r, "seq_download"),
		FirstLast:    formBool(r, "first_last_piece"),
		Actor:        "ui",
	}
	req.Limits = qbit.Limits{
		UploadBytes:   formInt(r, "upload_limit"),
		DownloadBytes: formInt(r, "download_limit"),
		Ratio:         formFloat(r, "ratio_limit"),
		SeedingTime:   formInt(r, "seeding_time_limit"),
	}

	if r.MultipartForm != nil {
		for _, fh := range r.MultipartForm.File["file"] {
			f, err := fh.Open()
			if err != nil {
				s.failErr(w, r, err)
				return
			}
			data, err := io.ReadAll(io.LimitReader(f, maxUpload))
			f.Close()
			if err != nil {
				s.failErr(w, r, err)
				return
			}
			req.Files = append(req.Files, qbit.NamedFile{Name: fh.Filename, Data: data})
		}
	}

	res, err := s.Actions.Add(r.Context(), s.Indexer, req)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	status := http.StatusOK
	if len(res.Added) == 0 && len(res.Failed) > 0 {
		status = http.StatusBadGateway
	} else if len(res.Failed) > 0 {
		status = http.StatusMultiStatus
	}
	s.ok(w, r, status, res)
}

func formValues(r *http.Request, key string) []string {
	if r.MultipartForm == nil {
		return nil
	}
	var out []string
	for _, v := range r.MultipartForm.Value[key] {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func formBool(r *http.Request, key string) bool {
	v, _ := strconv.ParseBool(r.FormValue(key))
	return v
}

func formInt(r *http.Request, key string) *int64 {
	raw := strings.TrimSpace(r.FormValue(key))
	if raw == "" {
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func formFloat(r *http.Request, key string) *float64 {
	raw := strings.TrimSpace(r.FormValue(key))
	if raw == "" {
		return nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil
	}
	return &n
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ── Stats, audit, health ─────────────────────────────────────────────────

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.Store.Stats(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	since, err := rangeSince(r.URL.Query().Get("range"), time.Now().Unix())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	instanceSeries, err := s.Store.Rollups(r.Context(), "instance", since)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	trackerSeries, err := s.Store.Rollups(r.Context(), "tracker", since)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{
		"stats":     st,
		"instances": instanceSeries,
		"trackers":  trackerSeries,
	})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	entries, err := s.Store.Audit(r.Context(), limit, before)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if entries == nil {
		entries = []model.AuditEntry{}
	}
	next := ""
	if len(entries) > 0 {
		next = strconv.FormatInt(entries[len(entries)-1].ID, 10)
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": entries, "next_cursor": next})
}

// handleHealthz deliberately does not depend on instance reachability: an
// orchestrator must not restart the service because a remote seedbox
// rebooted.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DB().PingContext(r.Context()); err != nil {
		s.fail(w, r, http.StatusServiceUnavailable, "unhealthy", err.Error(), nil)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"status": "ok", "version": s.Version})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	applied, available, pending, err := s.Store.SchemaStatus(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if len(pending) > 0 {
		s.fail(w, r, http.StatusServiceUnavailable, "migrations_pending",
			fmt.Sprintf("%d migration(s) pending", len(pending)), nil)
		return
	}
	instances, err := s.Store.ListInstances(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	polled := false
	for _, in := range instances {
		if in.LastOKAt > 0 {
			polled = true
			break
		}
	}
	// With no instances configured yet the service is still ready: that is
	// exactly the state a fresh install is in.
	ready := polled || len(instances) == 0
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	s.ok(w, r, status, map[string]any{
		"ready": ready, "schema": applied, "schema_available": available,
		"instances": len(instances),
	})
}
