// Package qbit is a client for the qBittorrent Web API v2. It knows
// nothing about the store or the config file: it takes connection details
// and returns typed results.
package qbit

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Errors callers are expected to branch on.
var (
	// ErrUnauthorised means the credentials were rejected. Distinct from a
	// transport failure, because the remedy is different: fix the password,
	// not wait for the network.
	ErrUnauthorised = errors.New("qbit: credentials rejected")
	// ErrForbidden means the session expired mid-request; the client
	// re-authenticates and retries once on its own.
	ErrForbidden = errors.New("qbit: session expired")
	// ErrBanned is qBittorrent's IP ban after repeated failed logins.
	ErrBanned = errors.New("qbit: client banned by too many failed logins")
)

// Config describes one instance.
type Config struct {
	BaseURL       string
	Username      string
	Password      string
	TLSSkipVerify bool
	Timeout       time.Duration
}

// Client talks to one qBittorrent instance. It is safe for concurrent use;
// the login mutex serialises re-authentication so a burst of 403s produces
// one login, not ten.
type Client struct {
	cfg  Config
	http *http.Client

	mu         sync.Mutex
	loggedIn   bool
	apiVersion string
	appVersion string
}

// New builds a client. The cookie jar holds the SID cookie qBittorrent
// issues on login.
func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("qbit: base URL is empty")
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("qbit: bad base URL %q: %w", base, err)
	}
	cfg.BaseURL = base
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	}
	if cfg.TLSSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		cfg:  cfg,
		http: &http.Client{Jar: jar, Timeout: cfg.Timeout, Transport: transport},
	}, nil
}

// Versions returns the probed Web API and application versions. They are
// cached from login; the API version decides endpoint naming.
func (c *Client) Versions() (api, app string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.apiVersion, c.appVersion
}

// ── Transport ────────────────────────────────────────────────────────────

func (c *Client) url(path string) string { return c.cfg.BaseURL + "/api/v2/" + path }

// do performs a request, logging in first if needed and retrying once on a
// 403 (the session expired between calls).
func (c *Client) do(ctx context.Context, method, path string, form url.Values) ([]byte, error) {
	if err := c.ensureLogin(ctx); err != nil {
		return nil, err
	}
	body, err := c.request(ctx, method, path, form)
	if errors.Is(err, ErrForbidden) {
		c.invalidate()
		if err := c.ensureLogin(ctx); err != nil {
			return nil, err
		}
		return c.request(ctx, method, path, form)
	}
	return body, err
}

func (c *Client) request(ctx context.Context, method, path string, form url.Values) ([]byte, error) {
	var (
		req *http.Request
		err error
	)
	if method == http.MethodGet {
		u := c.url(path)
		if len(form) > 0 {
			u += "?" + form.Encode()
		}
		req, err = http.NewRequestWithContext(ctx, method, u, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, c.url(path),
			strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if err != nil {
		return nil, err
	}
	// qBittorrent rejects cross-origin-looking requests without a Referer
	// matching its own address.
	req.Header.Set("Referer", c.cfg.BaseURL)
	return c.send(req)
}

func (c *Client) send(req *http.Request) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("qbit: %s %s: %w", req.Method, req.URL.Path, err)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))

	// Any 2xx is success. qBittorrent answers 200 with a short body for
	// most calls, but returns 204 No Content for some — notably
	// /auth/login when authentication is bypassed for the caller's subnet,
	// which is a common seedbox and localhost setup.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil {
			return nil, fmt.Errorf("qbit: reading response: %w", readErr)
		}
		return body, nil
	}
	switch resp.StatusCode {
	case http.StatusForbidden:
		return nil, ErrForbidden
	case http.StatusUnauthorized:
		return nil, ErrUnauthorised
	default:
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("qbit: %s %s: %s: %s",
			req.Method, req.URL.Path, resp.Status, msg)
	}
}

func (c *Client) invalidate() {
	c.mu.Lock()
	c.loggedIn = false
	c.mu.Unlock()
}

// ensureLogin authenticates if the client has no live session.
func (c *Client) ensureLogin(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loggedIn {
		return nil
	}

	form := url.Values{"username": {c.cfg.Username}, "password": {c.cfg.Password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("auth/login"),
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.cfg.BaseURL)

	body, err := c.send(req)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return ErrBanned
		}
		return err
	}
	// qBittorrent says "Ok." on success and "Fails." on bad credentials,
	// but returns an empty 204 when it is configured to bypass
	// authentication for this client. Only an explicit rejection is a
	// failure; anything else that reached 2xx counts as a live session.
	if strings.EqualFold(strings.TrimSpace(string(body)), "Fails.") {
		return ErrUnauthorised
	}
	c.loggedIn = true

	// Probe versions while the lock is held: the API version selects
	// endpoint names for every later call.
	if v, err := c.rawGet(ctx, "app/webapiVersion"); err == nil {
		c.apiVersion = strings.TrimSpace(string(v))
	}
	if v, err := c.rawGet(ctx, "app/version"); err == nil {
		c.appVersion = strings.TrimSpace(string(v))
	}
	return nil
}

// rawGet is a GET that does not go through the login check, for use while
// the login mutex is held.
func (c *Client) rawGet(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", c.cfg.BaseURL)
	return c.send(req)
}

// Login authenticates eagerly, which is what the connectivity test wants.
func (c *Client) Login(ctx context.Context) error { return c.ensureLogin(ctx) }

// ── Version-dependent endpoint naming ────────────────────────────────────

// usesStopStart reports whether this instance speaks the qBittorrent 5.0
// endpoint names: /torrents/pause and /torrents/resume were renamed to
// /torrents/stop and /torrents/start in Web API 2.11. This is the single
// most likely source of "works on my seedbox, not yours", so it is probed
// rather than assumed.
//
// It logs in first when the version is not yet known: the endpoint name is
// chosen before the request is built, so probing lazily inside do() would
// make the first call after startup always pick the older name.
func (c *Client) usesStopStart(ctx context.Context) bool {
	c.mu.Lock()
	known := c.apiVersion != ""
	c.mu.Unlock()
	if !known {
		// A login failure is not reported here: the request that follows
		// makes the same call and surfaces the real error.
		_ = c.ensureLogin(ctx)
	}
	c.mu.Lock()
	v := c.apiVersion
	c.mu.Unlock()
	return compareVersions(v, "2.11") >= 0
}

// compareVersions compares dotted numeric versions. Unparsable parts sort
// as zero, and a missing version compares as older than everything.
func compareVersions(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(strings.TrimLeft(pa[i], "v"))
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(strings.TrimLeft(pb[i], "v"))
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// ── Reads ────────────────────────────────────────────────────────────────

// MainData is qBittorrent's incremental sync payload. Torrent entries are
// partial on an update: only changed fields are present, which is why they
// stay as maps until the poller merges them into its view.
type MainData struct {
	RID             int64                     `json:"rid"`
	FullUpdate      bool                      `json:"full_update"`
	Torrents        map[string]map[string]any `json:"torrents"`
	TorrentsRemoved []string                  `json:"torrents_removed"`
	Categories      map[string]struct {
		Name     string `json:"name"`
		SavePath string `json:"savePath"`
	} `json:"categories"`
	CategoriesRemoved []string       `json:"categories_removed"`
	Tags              []string       `json:"tags"`
	TagsRemoved       []string       `json:"tags_removed"`
	ServerState       map[string]any `json:"server_state"`
}

// SyncMainData fetches changes since rid. Passing 0 asks for a full
// snapshot; the reply says which it gave via FullUpdate.
func (c *Client) SyncMainData(ctx context.Context, rid int64) (*MainData, error) {
	body, err := c.do(ctx, http.MethodGet, "sync/maindata",
		url.Values{"rid": {strconv.FormatInt(rid, 10)}})
	if err != nil {
		return nil, err
	}
	var md MainData
	if err := json.Unmarshal(body, &md); err != nil {
		return nil, fmt.Errorf("qbit: decoding maindata: %w", err)
	}
	return &md, nil
}

// TorrentCount returns how many torrents the instance holds, used by the
// connectivity test to prove the credentials actually work for reads.
func (c *Client) TorrentCount(ctx context.Context) (int, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/info", nil)
	if err != nil {
		return 0, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal(body, &list); err != nil {
		return 0, fmt.Errorf("qbit: decoding torrent list: %w", err)
	}
	return len(list), nil
}

// Tracker is one announce entry as qBittorrent reports it.
type Tracker struct {
	URL      string `json:"url"`
	Status   int    `json:"status"`
	Tier     int    `json:"tier"`
	NumPeers int    `json:"num_peers"`
	Msg      string `json:"msg"`
}

// Trackers returns a torrent's announce list. qBittorrent includes three
// pseudo-entries (DHT, PeX, LSD) which are filtered out here: they are not
// trackers and would pollute attribution.
func (c *Client) Trackers(ctx context.Context, hash string) ([]Tracker, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/trackers", url.Values{"hash": {hash}})
	if err != nil {
		return nil, err
	}
	var list []Tracker
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("qbit: decoding trackers: %w", err)
	}
	out := make([]Tracker, 0, len(list))
	for _, t := range list {
		switch strings.ToLower(strings.TrimSpace(t.URL)) {
		case "** [dht] **", "** [pex] **", "** [lsd] **":
			continue
		}
		if strings.HasPrefix(t.URL, "**") {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

// Preferences returns the instance's settings, of which the UI uses the
// default save path.
func (c *Client) Preferences(ctx context.Context) (map[string]any, error) {
	body, err := c.do(ctx, http.MethodGet, "app/preferences", nil)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("qbit: decoding preferences: %w", err)
	}
	return out, nil
}

// Categories returns the instance's categories and their save paths.
func (c *Client) Categories(ctx context.Context) (map[string]string, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/categories", nil)
	if err != nil {
		return nil, err
	}
	var raw map[string]struct {
		Name     string `json:"name"`
		SavePath string `json:"savePath"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("qbit: decoding categories: %w", err)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[k] = v.SavePath
	}
	return out, nil
}

// Tags returns the instance's tags.
func (c *Client) Tags(ctx context.Context) ([]string, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/tags", nil)
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("qbit: decoding tags: %w", err)
	}
	return out, nil
}

// Peers passes a torrent's peer list straight through; it is never cached.
func (c *Client) Peers(ctx context.Context, hash string) (map[string]any, error) {
	body, err := c.do(ctx, http.MethodGet, "sync/torrentPeers",
		url.Values{"hash": {hash}, "rid": {"0"}})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("qbit: decoding peers: %w", err)
	}
	return out, nil
}

// Files returns a torrent's file list.
func (c *Client) Files(ctx context.Context, hash string) ([]map[string]any, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/files", url.Values{"hash": {hash}})
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("qbit: decoding files: %w", err)
	}
	return out, nil
}

// ── Writes ───────────────────────────────────────────────────────────────

// hashList renders qBittorrent's pipe-separated hash parameter, which is
// what lets one call act on a whole batch.
func hashList(hashes []string) string { return strings.Join(hashes, "|") }

func (c *Client) post(ctx context.Context, path string, form url.Values) error {
	_, err := c.do(ctx, http.MethodPost, path, form)
	return err
}

// Start resumes torrents, using the endpoint name this instance speaks.
func (c *Client) Start(ctx context.Context, hashes []string) error {
	path := "torrents/resume"
	if c.usesStopStart(ctx) {
		path = "torrents/start"
	}
	return c.post(ctx, path, url.Values{"hashes": {hashList(hashes)}})
}

// Stop pauses torrents.
func (c *Client) Stop(ctx context.Context, hashes []string) error {
	path := "torrents/pause"
	if c.usesStopStart(ctx) {
		path = "torrents/stop"
	}
	return c.post(ctx, path, url.Values{"hashes": {hashList(hashes)}})
}

// Recheck re-verifies torrent data against its pieces.
func (c *Client) Recheck(ctx context.Context, hashes []string) error {
	return c.post(ctx, "torrents/recheck", url.Values{"hashes": {hashList(hashes)}})
}

// Reannounce forces an announce to the trackers.
func (c *Client) Reannounce(ctx context.Context, hashes []string) error {
	return c.post(ctx, "torrents/reannounce", url.Values{"hashes": {hashList(hashes)}})
}

// SetForceStart toggles ignoring queue limits.
func (c *Client) SetForceStart(ctx context.Context, hashes []string, enabled bool) error {
	return c.post(ctx, "torrents/setForceStart", url.Values{
		"hashes": {hashList(hashes)}, "value": {strconv.FormatBool(enabled)}})
}

// SetAutoManagement toggles qBittorrent's automatic torrent management.
func (c *Client) SetAutoManagement(ctx context.Context, hashes []string, enabled bool) error {
	return c.post(ctx, "torrents/setAutoManagement", url.Values{
		"hashes": {hashList(hashes)}, "enable": {strconv.FormatBool(enabled)}})
}

// SetCategory assigns a category. An empty string clears it.
func (c *Client) SetCategory(ctx context.Context, hashes []string, category string) error {
	return c.post(ctx, "torrents/setCategory", url.Values{
		"hashes": {hashList(hashes)}, "category": {category}})
}

// AddTags adds tags to torrents.
func (c *Client) AddTags(ctx context.Context, hashes, tags []string) error {
	return c.post(ctx, "torrents/addTags", url.Values{
		"hashes": {hashList(hashes)}, "tags": {strings.Join(tags, ",")}})
}

// RemoveTags removes tags from torrents.
func (c *Client) RemoveTags(ctx context.Context, hashes, tags []string) error {
	return c.post(ctx, "torrents/removeTags", url.Values{
		"hashes": {hashList(hashes)}, "tags": {strings.Join(tags, ",")}})
}

// SetLocation moves torrent data to a new path.
func (c *Client) SetLocation(ctx context.Context, hashes []string, location string) error {
	return c.post(ctx, "torrents/setLocation", url.Values{
		"hashes": {hashList(hashes)}, "location": {location}})
}

// Limits are the per-torrent caps. A nil field is left unchanged.
type Limits struct {
	UploadBytes   *int64
	DownloadBytes *int64
	Ratio         *float64
	SeedingTime   *int64 // minutes, as qBittorrent counts it
}

// SetLimits applies whichever limits are set, in as few calls as possible.
func (c *Client) SetLimits(ctx context.Context, hashes []string, l Limits) error {
	hs := hashList(hashes)
	if l.UploadBytes != nil {
		if err := c.post(ctx, "torrents/setUploadLimit", url.Values{
			"hashes": {hs}, "limit": {strconv.FormatInt(*l.UploadBytes, 10)}}); err != nil {
			return err
		}
	}
	if l.DownloadBytes != nil {
		if err := c.post(ctx, "torrents/setDownloadLimit", url.Values{
			"hashes": {hs}, "limit": {strconv.FormatInt(*l.DownloadBytes, 10)}}); err != nil {
			return err
		}
	}
	if l.Ratio != nil || l.SeedingTime != nil {
		ratio, seed := "-2", "-2" // -2 means "use the global limit"
		if l.Ratio != nil {
			ratio = strconv.FormatFloat(*l.Ratio, 'f', -1, 64)
		}
		if l.SeedingTime != nil {
			seed = strconv.FormatInt(*l.SeedingTime, 10)
		}
		if err := c.post(ctx, "torrents/setShareLimits", url.Values{
			"hashes": {hs}, "ratioLimit": {ratio}, "seedingTimeLimit": {seed},
			"inactiveSeedingTimeLimit": {"-2"}}); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes torrents, optionally erasing their data.
func (c *Client) Delete(ctx context.Context, hashes []string, deleteFiles bool) error {
	return c.post(ctx, "torrents/delete", url.Values{
		"hashes": {hashList(hashes)}, "deleteFiles": {strconv.FormatBool(deleteFiles)}})
}

// AddOptions configures an add. Files and URLs may be combined.
type AddOptions struct {
	Files          []NamedFile
	URLs           []string
	SavePath       string
	Category       string
	Tags           []string
	Paused         bool
	SkipChecking   bool
	SequentialDL   bool
	FirstLastPiece bool
	Rename         string
	Limits         Limits
	AutoTMM        *bool
}

// NamedFile is one uploaded .torrent.
type NamedFile struct {
	Name string
	Data []byte
}

// Add uploads torrents. Sending it as multipart is what lets files and
// options travel in one request.
func (c *Client) Add(ctx context.Context, opt AddOptions) error {
	if len(opt.Files) == 0 && len(opt.URLs) == 0 {
		return errors.New("qbit: nothing to add")
	}
	if err := c.ensureLogin(ctx); err != nil {
		return err
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	for _, f := range opt.Files {
		part, err := mw.CreateFormFile("torrents", f.Name)
		if err != nil {
			return err
		}
		if _, err := part.Write(f.Data); err != nil {
			return err
		}
	}
	fields := map[string]string{}
	if len(opt.URLs) > 0 {
		fields["urls"] = strings.Join(opt.URLs, "\n")
	}
	if opt.SavePath != "" {
		fields["savepath"] = opt.SavePath
	}
	if opt.Category != "" {
		fields["category"] = opt.Category
	}
	if len(opt.Tags) > 0 {
		fields["tags"] = strings.Join(opt.Tags, ",")
	}
	if opt.Paused {
		// Renamed alongside pause/resume in 5.0.
		if c.usesStopStart(ctx) {
			fields["stopped"] = "true"
		} else {
			fields["paused"] = "true"
		}
	}
	if opt.SkipChecking {
		fields["skip_checking"] = "true"
	}
	if opt.SequentialDL {
		fields["sequentialDownload"] = "true"
	}
	if opt.FirstLastPiece {
		fields["firstLastPiecePrio"] = "true"
	}
	if opt.Rename != "" {
		fields["rename"] = opt.Rename
	}
	if opt.AutoTMM != nil {
		fields["autoTMM"] = strconv.FormatBool(*opt.AutoTMM)
	}
	if opt.Limits.UploadBytes != nil {
		fields["upLimit"] = strconv.FormatInt(*opt.Limits.UploadBytes, 10)
	}
	if opt.Limits.DownloadBytes != nil {
		fields["dlLimit"] = strconv.FormatInt(*opt.Limits.DownloadBytes, 10)
	}
	if opt.Limits.Ratio != nil {
		fields["ratioLimit"] = strconv.FormatFloat(*opt.Limits.Ratio, 'f', -1, 64)
	}
	if opt.Limits.SeedingTime != nil {
		fields["seedingTimeLimit"] = strconv.FormatInt(*opt.Limits.SeedingTime, 10)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return err
		}
	}
	if err := mw.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("torrents/add"), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Referer", c.cfg.BaseURL)

	body, err := c.send(req)
	if errors.Is(err, ErrForbidden) {
		c.invalidate()
		return fmt.Errorf("qbit: add rejected after session expiry: %w", err)
	}
	if err != nil {
		return err
	}
	// qBittorrent answers "Fails." with HTTP 200 when it rejects every
	// torrent in the request.
	if strings.TrimSpace(string(body)) == "Fails." {
		return errors.New("qbit: instance rejected the torrent (already present, or not a valid torrent)")
	}
	return nil
}

// Export returns the .torrent bytes for a torrent already on the
// instance. This is what makes cross-seeding to a second instance
// possible without going back to the tracker for the file.
func (c *Client) Export(ctx context.Context, hash string) ([]byte, error) {
	body, err := c.do(ctx, http.MethodGet, "torrents/export", url.Values{"hash": {hash}})
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("qbit: export of %s returned no data", hash)
	}
	return body, nil
}
