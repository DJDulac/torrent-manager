package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

func (s *Server) handleListTrackers(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListTrackers(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if list == nil {
		list = []model.Tracker{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": list})
}

type trackerInput struct {
	Slug    string   `json:"slug"`
	Name    string   `json:"name"`
	SiteURL string   `json:"site_url"`
	Hosts   []string `json:"hosts"`
}

// handleCreateTracker adds a tracker by hand, for a private tracker
// Prowlarr does not index. Everything else about it works the same way,
// minus search and categories.
func (s *Server) handleCreateTracker(w http.ResponseWriter, r *http.Request) {
	input, err := decode[trackerInput](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if strings.TrimSpace(input.Name) == "" {
		s.failErr(w, r, fmt.Errorf("%w: name is required", action.ErrValidation))
		return
	}
	slug := input.Slug
	if strings.TrimSpace(slug) == "" {
		slug = indexer.Slugify(input.Name)
	}
	if slug == "" {
		s.failErr(w, r, fmt.Errorf("%w: name must contain letters or digits", action.ErrValidation))
		return
	}

	id, err := s.Store.UpsertTracker(r.Context(), model.Tracker{
		Slug: slug, Name: input.Name, SiteURL: input.SiteURL,
	})
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	for _, host := range input.Hosts {
		if err := s.Store.AddTrackerHost(r.Context(), id, host); err != nil {
			s.failErr(w, r, err)
			return
		}
	}
	s.Risk.Trigger()
	s.ok(w, r, http.StatusCreated, map[string]any{"slug": slug})
}

func (s *Server) handleUpdateTracker(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	existing, err := s.Store.GetTracker(r.Context(), slug)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	input, err := decode[trackerInput](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if input.Name != "" {
		existing.Name = input.Name
	}
	if input.SiteURL != "" {
		existing.SiteURL = input.SiteURL
	}
	id, err := s.Store.UpsertTracker(r.Context(), existing)
	if err != nil {
		s.failErr(w, r, err)
		return
	}

	if input.Hosts != nil {
		// Reconcile the host set: add what is new, unbind what was removed.
		want := map[string]struct{}{}
		for _, h := range input.Hosts {
			host := store.NormaliseHost(h)
			if host == "" {
				continue
			}
			want[host] = struct{}{}
			if err := s.Store.AddTrackerHost(r.Context(), id, host); err != nil {
				s.failErr(w, r, err)
				return
			}
		}
		for _, h := range existing.Hosts {
			if _, keep := want[h]; !keep {
				if err := s.Store.RemoveTrackerHost(r.Context(), h); err != nil {
					s.failErr(w, r, err)
					return
				}
			}
		}
	}
	s.Risk.Trigger()
	s.ok(w, r, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleDeleteTracker(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteTracker(r.Context(), r.PathValue("slug")); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.Risk.Trigger()
	s.ok(w, r, http.StatusOK, map[string]string{"status": "deleted"})
}

// policyInput mirrors model.Policy but takes durations in seconds, which
// is what the UI's inputs produce.
type policyInput struct {
	MinSeedTime *int64   `json:"min_seed_time"`
	MinRatio    *float64 `json:"min_ratio"`
	HNRWindow   *int64   `json:"hnr_window"`
	TargetRatio *float64 `json:"target_ratio"`
	MaxActive   *int64   `json:"max_active"`
	RequireBoth bool     `json:"require_both"`
	Notes       string   `json:"notes"`
}

func (s *Server) handleSetPolicy(w http.ResponseWriter, r *http.Request) {
	k, err := s.Store.GetTracker(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	input, err := decode[policyInput](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	for name, v := range map[string]*int64{
		"min_seed_time": input.MinSeedTime, "hnr_window": input.HNRWindow,
		"max_active": input.MaxActive,
	} {
		if v != nil && *v < 0 {
			s.failErr(w, r, fmt.Errorf("%w: %s must not be negative", action.ErrValidation, name))
			return
		}
	}
	if input.MinRatio != nil && *input.MinRatio < 0 {
		s.failErr(w, r, fmt.Errorf("%w: min_ratio must not be negative", action.ErrValidation))
		return
	}

	p := model.Policy{
		MinSeedTime: input.MinSeedTime,
		MinRatio:    input.MinRatio,
		HNRWindow:   input.HNRWindow,
		TargetRatio: input.TargetRatio,
		MaxActive:   input.MaxActive,
		RequireBoth: input.RequireBoth,
		Notes:       input.Notes,
	}
	if err := s.Store.SetPolicy(r.Context(), k.ID, p); err != nil {
		s.failErr(w, r, err)
		return
	}
	// Time passing alone can change a verdict, and so can this: recompute
	// now rather than at the next hourly pass.
	s.Risk.Trigger()
	s.ok(w, r, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleTrackerCategories(w http.ResponseWriter, r *http.Request) {
	k, err := s.Store.GetTracker(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	cats, err := s.Store.Categories(r.Context(), k.ID)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if cats == nil {
		cats = []model.Category{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": cats})
}

// handleUnattributedHosts powers the "assign to a tracker?" prompt: one
// click there resolves every torrent announcing to that host.
func (s *Server) handleUnattributedHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.Store.UnattributedHosts(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if hosts == nil {
		hosts = []store.UnattributedHost{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": hosts})
}

// ── Prowlarr ─────────────────────────────────────────────────────────────

func (s *Server) handleGetProwlarr(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Store.GetProwlarr(r.Context())
	if err != nil {
		if err == store.ErrNotFound {
			s.ok(w, r, http.StatusOK, map[string]any{"configured": false})
			return
		}
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{
		"configured": true,
		"base_url":   cfg.BaseURL,
		"enabled":    cfg.Enabled,
		// The key itself never leaves the process; only whether one is set.
		"api_key_set":   cfg.APIKey != "" || cfg.Undecryptable,
		"undecryptable": cfg.Undecryptable,
		"last_sync_at":  cfg.LastSyncAt,
		"last_error":    cfg.LastError,
	})
}

func (s *Server) handleSetProwlarr(w http.ResponseWriter, r *http.Request) {
	input, err := decode[struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
		Enabled *bool  `json:"enabled"`
	}](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if strings.TrimSpace(input.BaseURL) == "" {
		s.failErr(w, r, fmt.Errorf("%w: base_url is required", action.ErrValidation))
		return
	}

	key := input.APIKey
	if key == "" {
		// An empty key means "keep the stored one", which is also what
		// lets the UI show the form without the secret in it.
		existing, err := s.Store.GetProwlarr(r.Context())
		if err != nil {
			s.failErr(w, r, fmt.Errorf("%w: api_key is required", action.ErrValidation))
			return
		}
		key = existing.APIKey
	}

	ctx, cancel := contextWithTimeout(r, 30*1e9)
	defer cancel()
	count, err := s.Indexer.Test(ctx, input.BaseURL, key)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "prowlarr_unreachable", err.Error(), nil)
		return
	}

	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	if err := s.Store.SetProwlarr(r.Context(), store.ProwlarrConfig{
		BaseURL: strings.TrimRight(strings.TrimSpace(input.BaseURL), "/"),
		APIKey:  input.APIKey,
		Enabled: enabled,
	}); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{"status": "saved", "indexers": count})
}

func (s *Server) handleDeleteProwlarr(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteProwlarr(r.Context()); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.Log.Info().Msg("prowlarr configuration removed; trackers keep their policies")
	s.ok(w, r, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleProwlarrSync(w http.ResponseWriter, r *http.Request) {
	res, err := s.Indexer.Sync(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.Risk.Trigger()

	// Same convention as a multi-instance action: a partial success is a
	// 207 and names both halves, because the operator needs to know which
	// trackers did not make it.
	status := http.StatusOK
	switch {
	case res.Ok():
	case res.Trackers > 0:
		status = http.StatusMultiStatus
	default:
		status = http.StatusBadGateway
	}
	s.ok(w, r, status, res)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	req := indexer.SearchRequest{
		Query:    strings.TrimSpace(q.Get("q")),
		Trackers: multi(q, "indexer"),
		Type:     q.Get("type"),
	}
	req.Trackers = append(req.Trackers, multi(q, "tracker")...)
	for _, raw := range multi(q, "cat") {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			s.failErr(w, r, fmt.Errorf("%w: cat %q is not a number", action.ErrValidation, raw))
			return
		}
		req.Categories = append(req.Categories, n)
	}
	if raw := q.Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			req.Limit = n
		}
	}

	res, err := s.Indexer.Search(r.Context(), req)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if res.Items == nil {
		res.Items = []indexer.Item{}
	}
	if res.IndexersFailed == nil {
		res.IndexersFailed = []indexer.IndexerError{}
	}
	s.ok(w, r, http.StatusOK, res)
}
