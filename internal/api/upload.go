package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/upload"
)

// uploadTemplateInput is the editable shape. An empty announce means
// "keep the stored one", so the UI never round-trips a passkey.
type uploadTemplateInput struct {
	Enabled         *bool  `json:"enabled"`
	TitleFormat     string `json:"title_format"`
	Description     string `json:"description"`
	SourceFlag      string `json:"source_flag"`
	SetPrivate      *bool  `json:"set_private"`
	AnnounceURL     string `json:"announce_url"`
	MinDescription  int    `json:"min_description"`
	DefaultCategory int64  `json:"default_category"`
	UploadURL       string `json:"upload_url"`
	Rules           string `json:"rules"`
}

func (s *Server) handleGetUploadTemplate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if _, err := s.Store.GetTracker(r.Context(), slug); err != nil {
		s.failErr(w, r, err)
		return
	}
	template, err := s.Store.UploadTemplate(r.Context(), slug)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	// The defaults travel alongside so the editor can show what a blank
	// field will actually produce.
	s.ok(w, r, http.StatusOK, map[string]any{
		"template": template,
		"defaults": map[string]string{
			"title_format": upload.DefaultTitle,
			"description":  upload.DefaultDescription,
		},
	})
}

func (s *Server) handleSetUploadTemplate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	input, err := decode[uploadTemplateInput](r, 256<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}

	template := model.UploadTemplate{
		TrackerSlug:     slug,
		Enabled:         input.Enabled == nil || *input.Enabled,
		TitleFormat:     input.TitleFormat,
		Description:     input.Description,
		SourceFlag:      strings.TrimSpace(input.SourceFlag),
		SetPrivate:      input.SetPrivate == nil || *input.SetPrivate,
		AnnounceURL:     strings.TrimSpace(input.AnnounceURL),
		MinDescription:  input.MinDescription,
		DefaultCategory: input.DefaultCategory,
		UploadURL:       strings.TrimSpace(input.UploadURL),
		Rules:           input.Rules,
	}
	if template.MinDescription < 0 {
		s.failErr(w, r, fmt.Errorf("%w: min_description must not be negative", action.ErrValidation))
		return
	}
	// A template that will not render is caught here rather than at upload
	// time, when it would be much more annoying.
	if err := upload.Validate(template); err != nil {
		s.failErr(w, r, fmt.Errorf("%w: %v", action.ErrValidation, err))
		return
	}

	if err := s.Store.SetUploadTemplate(r.Context(), template); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleClearUploadAnnounce(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.ClearUploadAnnounce(r.Context(), r.PathValue("slug")); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]string{"status": "cleared"})
}

// ── Preparing an upload ───────────────────────────────────────────────────

type prepareInput struct {
	Tracker     string `json:"tracker"`
	Instance    int64  `json:"instance"`
	Hash        string `json:"hash"`
	Category    string `json:"category"`
	Title       string `json:"title"`
	MediaInfo   string `json:"mediainfo"`
	NFO         string `json:"nfo"`
	Screenshots string `json:"screenshots"`
	Notes       string `json:"notes"`
	SaveDraft   bool   `json:"save_draft"`
}

func (in prepareInput) request(key string) upload.Request {
	req := upload.Request{
		LayoutKey: key,
		Tracker:   in.Tracker,
		Category:  in.Category,
		SaveDraft: in.SaveDraft,
		Draft: model.ContentDraft{
			LayoutKey:   key,
			Title:       in.Title,
			MediaInfo:   in.MediaInfo,
			NFO:         in.NFO,
			Screenshots: in.Screenshots,
			Notes:       in.Notes,
		},
	}
	if in.Instance != 0 && in.Hash != "" {
		req.Source = &model.TorrentRef{Instance: in.Instance, Hash: strings.ToLower(in.Hash)}
	}
	return req
}

func (s *Server) handlePrepareUpload(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	input, err := decode[prepareInput](r, 1<<20)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	result, err := s.Upload.Prepare(r.Context(), input.request(key))
	if err != nil {
		s.failUpload(w, r, err)
		return
	}
	if result.Warnings == nil {
		result.Warnings = []string{}
	}
	s.ok(w, r, http.StatusOK, result)
}

// handlePrepareTorrent serves the rewritten .torrent itself.
//
// It rebuilds rather than caching what prepare produced: a rewrite is
// deterministic, so the bytes are identical and there is no cache to go
// stale. The infohash the dialog shows is the one that downloads.
func (s *Server) handlePrepareTorrent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	input := prepareInput{Tracker: q.Get("tracker"), Hash: q.Get("hash")}
	instance, err := optInt(q, "instance")
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if instance != nil {
		input.Instance = *instance
	}

	data, filename, err := s.Upload.Torrent(r.Context(), input.request(r.PathValue("key")))
	if err != nil {
		s.failUpload(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "application/x-bittorrent")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(data); err != nil {
		s.Log.Warn().Err(err).Msg("writing prepared torrent")
	}
}

func (s *Server) handleGetDraft(w http.ResponseWriter, r *http.Request) {
	draft, err := s.Store.ContentDraft(r.Context(), r.PathValue("key"))
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, draft)
}

func (s *Server) handleSaveDraft(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	input, err := decode[prepareInput](r, 1<<20)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	draft := input.request(key).Draft
	if err := s.Store.SaveContentDraft(r.Context(), draft); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]string{"status": "saved"})
}

// failUpload maps the upload service's own validation error alongside the
// shared ones.
func (s *Server) failUpload(w http.ResponseWriter, r *http.Request, err error) {
	if strings.Contains(err.Error(), upload.ErrValidation.Error()) {
		s.fail(w, r, http.StatusUnprocessableEntity, "validation", err.Error(), nil)
		return
	}
	s.failErr(w, r, err)
}
