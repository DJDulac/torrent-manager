package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
)

// instanceInput is the editable shape of an instance. An empty password
// means "leave the stored one alone", so the UI never round-trips the
// secret.
type instanceInput struct {
	Name          string   `json:"name"`
	BaseURL       string   `json:"base_url"`
	Username      string   `json:"username"`
	Password      string   `json:"password"`
	Enabled       *bool    `json:"enabled"`
	PollInterval  *int64   `json:"poll_interval"`
	AllowedPaths  []string `json:"allowed_paths"`
	TLSSkipVerify bool     `json:"tls_skip_verify"`
}

func (in instanceInput) validate(requirePassword bool) error {
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: name is required", action.ErrValidation)
	}
	if strings.TrimSpace(in.BaseURL) == "" {
		return fmt.Errorf("%w: base_url is required", action.ErrValidation)
	}
	if !strings.HasPrefix(in.BaseURL, "http://") && !strings.HasPrefix(in.BaseURL, "https://") {
		return fmt.Errorf("%w: base_url must start with http:// or https://", action.ErrValidation)
	}
	if requirePassword && in.Password == "" {
		return fmt.Errorf("%w: password is required", action.ErrValidation)
	}
	return nil
}

func (in instanceInput) apply(dst *model.Instance) {
	dst.Name = strings.TrimSpace(in.Name)
	dst.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	dst.Username = in.Username
	if in.Password != "" {
		dst.Password = in.Password
	}
	if in.Enabled != nil {
		dst.Enabled = *in.Enabled
	}
	if in.PollInterval != nil {
		dst.PollInterval = time.Duration(*in.PollInterval) * time.Second
	}
	if in.AllowedPaths != nil {
		dst.AllowedPaths = in.AllowedPaths
	}
	dst.TLSSkipVerify = in.TLSSkipVerify
}

func (s *Server) handleListInstances(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListInstances(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if list == nil {
		list = []model.Instance{}
	}
	s.ok(w, r, http.StatusOK, map[string]any{"items": list})
}

// testResult is what a connectivity check reports.
type testResult struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	AppVersion string `json:"app_version,omitempty"`
	Torrents   int    `json:"torrents"`
}

// test logs in, probes the version and counts torrents, which is what
// proves the credentials work for reads rather than merely for login.
func (s *Server) test(r *http.Request, cfg qbit.Config) testResult {
	client, err := qbit.New(cfg)
	if err != nil {
		return testResult{Error: err.Error()}
	}
	ctx, cancel := contextWithTimeout(r, 20*time.Second)
	defer cancel()

	if err := client.Login(ctx); err != nil {
		return testResult{Error: err.Error()}
	}
	api, app := client.Versions()
	count, err := client.TorrentCount(ctx)
	if err != nil {
		return testResult{Error: err.Error(), APIVersion: api, AppVersion: app}
	}
	return testResult{OK: true, APIVersion: api, AppVersion: app, Torrents: count}
}

// handleCreateInstance tests connectivity before saving, so a broken entry
// is reported in the form rather than failing later in a log line nobody
// reads.
func (s *Server) handleCreateInstance(w http.ResponseWriter, r *http.Request) {
	input, err := decode[instanceInput](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if err := input.validate(true); err != nil {
		s.failErr(w, r, err)
		return
	}

	res := s.test(r, qbit.Config{
		BaseURL:       input.BaseURL,
		Username:      input.Username,
		Password:      input.Password,
		TLSSkipVerify: input.TLSSkipVerify,
		Timeout:       s.Config.Poll.Timeout,
	})
	if !res.OK {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", res.Error, nil)
		return
	}

	in := model.Instance{Enabled: true}
	input.apply(&in)
	created, err := s.Store.CreateInstance(r.Context(), in)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if in.TLSSkipVerify {
		s.Log.Warn().Str("instance_name", in.Name).
			Msg("instance configured with TLS verification disabled")
	}
	s.Pollers.Reload()
	s.ok(w, r, http.StatusCreated, map[string]any{"instance": created, "test": res})
}

func (s *Server) handleUpdateInstance(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	input, err := decode[instanceInput](r, 64<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if err := input.validate(false); err != nil {
		s.failErr(w, r, err)
		return
	}
	existing, err := s.Store.GetInstance(r.Context(), id)
	if err != nil {
		s.failErr(w, r, err)
		return
	}

	updated := existing
	updated.Password = "" // only set when the input carries a new one
	input.apply(&updated)

	password := updated.Password
	if password == "" {
		password = existing.Password
	}
	res := s.test(r, qbit.Config{
		BaseURL:       updated.BaseURL,
		Username:      updated.Username,
		Password:      password,
		TLSSkipVerify: updated.TLSSkipVerify,
		Timeout:       s.Config.Poll.Timeout,
	})
	if !res.OK {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", res.Error, nil)
		return
	}
	if err := s.Store.UpdateInstance(r.Context(), updated); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.Clients.Drop(id)
	s.Pollers.Reload()
	s.ok(w, r, http.StatusOK, map[string]any{"status": "saved", "test": res})
}

func (s *Server) handleDeleteInstance(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	in, err := s.Store.GetInstance(r.Context(), id)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	purge, _ := optBool(r.URL.Query(), "purge")
	if err := s.Store.DeleteInstance(r.Context(), id, purge != nil && *purge); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.Clients.Drop(id)
	s.Pollers.Reload()
	metrics.ForgetInstance(in.Name)
	s.Log.Info().Int64("instance", id).Str("instance_name", in.Name).Msg("instance removed")
	s.ok(w, r, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleTestInstance(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	in, err := s.Store.GetInstance(r.Context(), id)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if in.Undecryptable {
		s.fail(w, r, http.StatusUnprocessableEntity, "undecryptable",
			"stored password cannot be decrypted; re-enter it", nil)
		return
	}
	res := s.test(r, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       s.Config.Poll.Timeout,
	})
	s.ok(w, r, http.StatusOK, res)
}

// handleInstancePreferences surfaces the save paths, categories and tags
// the add dialog needs to offer.
func (s *Server) handleInstancePreferences(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	in, err := s.Store.GetInstance(r.Context(), id)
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
	ctx, cancel := contextWithTimeout(r, 20*time.Second)
	defer cancel()

	prefs, err := client.Preferences(ctx)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", err.Error(),
			map[string]any{"instance": id})
		return
	}
	categories, err := client.Categories(ctx)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", err.Error(),
			map[string]any{"instance": id})
		return
	}
	tags, err := client.Tags(ctx)
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "instance_unreachable", err.Error(),
			map[string]any{"instance": id})
		return
	}
	savePath, _ := prefs["save_path"].(string)
	s.ok(w, r, http.StatusOK, map[string]any{
		"save_path":     savePath,
		"categories":    categories,
		"tags":          tags,
		"allowed_paths": in.AllowedPaths,
	})
}
