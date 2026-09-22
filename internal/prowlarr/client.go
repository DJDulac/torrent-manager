// Package prowlarr is a client for the Prowlarr v1 API. Prowlarr is the
// tracker layer: it already maintains several hundred indexer definitions
// and their login flows, so this project holds no tracker credentials and
// ships no per-site definitions.
package prowlarr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrUnauthorised means the API key was rejected.
var ErrUnauthorised = errors.New("prowlarr: API key rejected")

// Config describes the Prowlarr server.
type Config struct {
	BaseURL string
	APIKey  string
	Timeout time.Duration
}

// Client talks to one Prowlarr server.
type Client struct {
	cfg  Config
	http *http.Client
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return nil, errors.New("prowlarr: base URL is empty")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("prowlarr: API key is empty")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout}}, nil
}

// get performs a GET, retrying once on a 5xx and never on a 4xx.
func (c *Client) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	u := c.cfg.BaseURL + "/api/v1/" + strings.TrimPrefix(path, "/")
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var lastErr error
	for attempt := range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		// The key goes in a header, never a query string, so it cannot end
		// up in a proxy log.
		req.Header.Set("X-Api-Key", c.cfg.APIKey)
		req.Header.Set("Accept", "application/json")

		body, status, err := c.do(req)
		switch {
		case err != nil:
			lastErr = err
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return nil, ErrUnauthorised
		case status >= 500:
			lastErr = fmt.Errorf("prowlarr: %s: HTTP %d", path, status)
		case status != http.StatusOK:
			msg := strings.TrimSpace(string(body))
			if len(msg) > 200 {
				msg = msg[:200]
			}
			return nil, fmt.Errorf("prowlarr: %s: HTTP %d: %s", path, status, msg)
		default:
			return body, nil
		}
		if attempt == 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return nil, lastErr
}

func (c *Client) do(req *http.Request) ([]byte, int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("prowlarr: %s: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return body, resp.StatusCode, err
}

// Ping verifies the base URL and key, which is what save-time validation
// in the UI calls.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.get(ctx, "health", nil)
	return err
}

// Category is one entry of an indexer's taxonomy.
type Category struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	SubCategories []Category `json:"subCategories"`
}

// Indexer is one configured tracker in Prowlarr.
type Indexer struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	DefinitionName string   `json:"definitionName"`
	Description    string   `json:"description"`
	Protocol       string   `json:"protocol"`
	Enable         bool     `json:"enable"`
	IndexerUrls    []string `json:"indexerUrls"`
	Capabilities   struct {
		Categories []Category `json:"categories"`
	} `json:"capabilities"`
	Fields []struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	} `json:"fields"`
}

// BaseURLField returns the indexer's configured site URL, which is often
// more accurate than the first entry of IndexerUrls.
func (i Indexer) BaseURLField() string {
	for _, f := range i.Fields {
		if f.Name == "baseUrl" {
			if s, ok := f.Value.(string); ok {
				return s
			}
		}
	}
	if len(i.IndexerUrls) > 0 {
		return i.IndexerUrls[0]
	}
	return ""
}

// Indexers lists configured indexers.
func (c *Client) Indexers(ctx context.Context) ([]Indexer, error) {
	body, err := c.get(ctx, "indexer", nil)
	if err != nil {
		return nil, err
	}
	var out []Indexer
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("prowlarr: decoding indexers: %w", err)
	}
	return out, nil
}

// Release is one search result: a candidate, not yet added anywhere.
type Release struct {
	GUID         string   `json:"guid"`
	Title        string   `json:"title"`
	Size         int64    `json:"size"`
	Seeders      int      `json:"seeders"`
	Leechers     int      `json:"leechers"`
	Grabs        int      `json:"grabs"`
	PublishDate  string   `json:"publishDate"`
	IndexerID    int64    `json:"indexerId"`
	Indexer      string   `json:"indexer"`
	DownloadURL  string   `json:"downloadUrl"`
	MagnetURL    string   `json:"magnetUrl"`
	InfoHash     string   `json:"infoHash"`
	InfoURL      string   `json:"infoUrl"`
	Protocol     string   `json:"protocol"`
	IndexerFlags []string `json:"indexerFlags"`
	Categories   []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"categories"`
}

// PublishedAt parses the publish date, returning 0 when absent.
func (r Release) PublishedAt() int64 {
	if r.PublishDate == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, r.PublishDate); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// SearchRequest scopes a search. An unscoped search hits every indexer at
// once, which is slow and a good way to trip tracker rate limits, so
// callers are expected to set IndexerIDs or Categories.
type SearchRequest struct {
	Query      string
	IndexerIDs []int64
	Categories []int64
	Type       string // search | tvsearch | moviesearch
	Limit      int
	Offset     int
}

// Search queries Prowlarr across the selected indexers.
func (c *Client) Search(ctx context.Context, req SearchRequest) ([]Release, error) {
	q := url.Values{}
	q.Set("query", req.Query)
	if req.Type == "" {
		req.Type = "search"
	}
	q.Set("type", req.Type)
	for _, id := range req.IndexerIDs {
		q.Add("indexerIds", strconv.FormatInt(id, 10))
	}
	for _, cat := range req.Categories {
		q.Add("categories", strconv.FormatInt(cat, 10))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	if req.Offset > 0 {
		q.Set("offset", strconv.Itoa(req.Offset))
	}

	body, err := c.get(ctx, "search", q)
	if err != nil {
		return nil, err
	}
	var out []Release
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("prowlarr: decoding search results: %w", err)
	}
	// This tool manages torrents; usenet results are not actionable here.
	filtered := out[:0]
	for _, r := range out {
		if strings.EqualFold(r.Protocol, "usenet") {
			continue
		}
		filtered = append(filtered, r)
	}
	return filtered, nil
}

// Download fetches a release's .torrent bytes. It is always done
// server-side: the download URL embeds the tracker passkey and must never
// reach the browser.
func (c *Client) Download(ctx context.Context, downloadURL string) ([]byte, error) {
	if downloadURL == "" {
		return nil, errors.New("prowlarr: release has no download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", c.cfg.APIKey)

	body, status, err := c.do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return nil, ErrUnauthorised
	case status != http.StatusOK:
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("prowlarr: fetching release: HTTP %d: %s", status, msg)
	}
	if len(body) == 0 {
		return nil, errors.New("prowlarr: release download was empty")
	}
	return body, nil
}

// FlattenCategories walks the nested category tree into a flat list,
// carrying the parent id. Prowlarr nests tracker-native categories under
// the normalised Newznab ones.
func FlattenCategories(cats []Category, parent int64, out *[]FlatCategory) {
	for _, c := range cats {
		*out = append(*out, FlatCategory{ID: c.ID, Name: c.Name, Parent: parent})
		if len(c.SubCategories) > 0 {
			FlattenCategories(c.SubCategories, c.ID, out)
		}
	}
}

// FlatCategory is one flattened taxonomy entry.
type FlatCategory struct {
	ID     int64
	Name   string
	Parent int64
}

// NewznabID maps a tracker-native category id to the normalised Newznab
// group (2000 Movies, 5000 TV, 3000 Audio…). Native ids matter for
// searching; normalised ids matter for filtering consistently across
// trackers.
func NewznabID(id, parent int64) int64 {
	pick := func(v int64) int64 {
		switch {
		case v >= 1000 && v < 10000:
			return (v / 1000) * 1000
		default:
			return 0
		}
	}
	if n := pick(id); n != 0 {
		return n
	}
	return pick(parent)
}
