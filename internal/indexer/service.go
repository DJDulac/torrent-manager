// Package indexer joins Prowlarr to the local mirror: it syncs tracker
// identity and taxonomy, proxies search, and annotates results with what
// is already on the instances. Prowlarr is optional throughout — without
// it, tracker grouping still works from announce hosts and search is
// simply unavailable.
package indexer

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/prowlarr"
	"github.com/sblah/torrent-manager/internal/store"
)

// ErrNotConfigured is returned when no Prowlarr server is set up. Callers
// turn this into a hidden search view, not an error page.
var ErrNotConfigured = errors.New("prowlarr is not configured")

// searchTTL caches a result set so paging and re-sorting in the UI do not
// re-hit trackers.
const searchTTL = 60 * time.Second

// releaseTTL is how long a release stays resolvable by guid for grabbing.
// Longer than the search cache: a user may deliberate before grabbing.
const releaseTTL = 15 * time.Minute

// Service owns Prowlarr access.
type Service struct {
	store *store.Store
	log   zerolog.Logger

	mu       sync.Mutex
	searches map[string]cachedSearch
	releases map[string]cachedRelease
}

type cachedSearch struct {
	result Result
	at     time.Time
}

type cachedRelease struct {
	release prowlarr.Release
	at      time.Time
}

// New returns a service.
func New(st *store.Store, log zerolog.Logger) *Service {
	return &Service{
		store:    st,
		log:      log.With().Str("component", "indexer").Logger(),
		searches: map[string]cachedSearch{},
		releases: map[string]cachedRelease{},
	}
}

// client builds a Prowlarr client from the stored configuration.
func (s *Service) client(ctx context.Context) (*prowlarr.Client, error) {
	cfg, err := s.store.GetProwlarr(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, ErrNotConfigured
	}
	if cfg.Undecryptable {
		return nil, errors.New("prowlarr: stored API key cannot be decrypted")
	}
	return prowlarr.New(prowlarr.Config{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey})
}

// Test verifies a candidate configuration before it is saved, so a wrong
// key is reported in the form rather than in a log line nobody reads.
func (s *Service) Test(ctx context.Context, baseURL, apiKey string) (indexers int, err error) {
	c, err := prowlarr.New(prowlarr.Config{BaseURL: baseURL, APIKey: apiKey})
	if err != nil {
		return 0, err
	}
	if err := c.Ping(ctx); err != nil {
		return 0, err
	}
	list, err := c.Indexers(ctx)
	if err != nil {
		return 0, err
	}
	return len(list), nil
}

// ── Sync ─────────────────────────────────────────────────────────────────

// SyncResult summarises an indexer sync. Failures are per indexer and do
// not stop the others: one tracker Prowlarr cannot describe must not cost
// you every tracker listed after it.
type SyncResult struct {
	Indexers   int            `json:"indexers"`
	Trackers   int            `json:"trackers"`
	Hosts      int            `json:"hosts"`
	Categories int            `json:"categories"`
	Skipped    int            `json:"skipped"`
	Failed     []IndexerError `json:"failed"`
	Warnings   []string       `json:"warnings"`
}

// Ok reports whether every torrent indexer synced.
func (r SyncResult) Ok() bool { return len(r.Failed) == 0 }

// Sync pulls indexers, their announce hosts and their taxonomy. It is
// idempotent: running it twice changes nothing the second time. A tracker
// whose indexer disappeared is never deleted — a disabled indexer does not
// mean the torrents stopped seeding.
//
// An indexer that cannot be saved is recorded and skipped, not fatal.
// Aborting the loop used to mean one malformed indexer silently cost you
// every indexer Prowlarr happened to list after it.
func (s *Service) Sync(ctx context.Context) (SyncResult, error) {
	res := SyncResult{Failed: []IndexerError{}, Warnings: []string{}}

	c, err := s.client(ctx)
	if err != nil {
		return res, err
	}
	indexers, err := c.Indexers(ctx)
	if err != nil {
		metrics.ProwlarrUp.Set(0)
		_ = s.store.SetProwlarrSyncResult(ctx, err.Error())
		return res, err
	}
	metrics.ProwlarrUp.Set(1)

	// Process in a stable order so "the first claim wins" below means the
	// same thing on every run. Prowlarr's own ordering is not guaranteed,
	// and an unstable winner would flip attribution back and forth.
	sort.Slice(indexers, func(i, j int) bool { return indexers[i].ID < indexers[j].ID })

	claimedSlug := map[string]int64{}
	claimedHost := map[string]int64{}

	for _, idx := range indexers {
		// Usenet indexers are skipped: this tool manages torrents.
		if strings.EqualFold(idx.Protocol, "usenet") {
			res.Skipped++
			continue
		}
		res.Indexers++

		if err := s.syncIndexer(ctx, idx, claimedSlug, claimedHost, &res); err != nil {
			label := idx.Name
			if label == "" {
				label = Slug(idx)
			}
			res.Failed = append(res.Failed, IndexerError{Tracker: label, Error: err.Error()})
			s.log.Warn().Err(err).
				Str("indexer", label).Int64("prowlarr_id", idx.ID).
				Msg("indexer did not sync; continuing with the rest")
		}
	}

	// Record the outcome either way, so Settings does not show a stale
	// "last synced" after a run that partly failed.
	summary := ""
	if !res.Ok() {
		summary = fmt.Sprintf("%d of %d indexer(s) failed: %s",
			len(res.Failed), res.Indexers, res.Failed[0].Tracker)
	}
	if err := s.store.SetProwlarrSyncResult(ctx, summary); err != nil {
		return res, err
	}
	if res.Ok() {
		metrics.ProwlarrSync.Set(float64(time.Now().Unix()))
	}

	ev := s.log.Info()
	if !res.Ok() {
		ev = s.log.Warn()
	}
	ev.
		Int("indexers", res.Indexers).Int("hosts", res.Hosts).
		Int("categories", res.Categories).Int("skipped", res.Skipped).
		Int("failed", len(res.Failed)).Int("warnings", len(res.Warnings)).
		Msg("prowlarr sync complete")
	return res, nil
}

// syncIndexer saves one indexer. Everything it can fail at is scoped to
// that indexer, so the caller can carry on with the next one.
func (s *Service) syncIndexer(ctx context.Context, idx prowlarr.Indexer,
	claimedSlug, claimedHost map[string]int64, res *SyncResult) error {

	slug := Slug(idx)
	if slug == "" {
		return fmt.Errorf("indexer %d has no name to derive a key from", idx.ID)
	}

	// Two Prowlarr entries for the same tracker — a site and its API
	// variant, say — share a definition name and so a slug. Upserting both
	// would silently merge them into one row, and whichever synced last
	// would win. Give the later one its own key instead.
	if owner, taken := claimedSlug[slug]; taken && owner != idx.ID {
		disambiguated := fmt.Sprintf("%s-%d", slug, idx.ID)
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"%q and Prowlarr indexer %d both derive the key %q; the latter is stored as %q",
			slug, idx.ID, slug, disambiguated))
		slug = disambiguated
	}
	claimedSlug[slug] = idx.ID

	trackerID, err := s.store.UpsertTracker(ctx, model.Tracker{
		Slug:           slug,
		Name:           idx.Name,
		SiteURL:        idx.BaseURLField(),
		ProwlarrID:     idx.ID,
		ProwlarrSynced: true,
	})
	if err != nil {
		return fmt.Errorf("saving tracker %s: %w", slug, err)
	}
	res.Trackers++

	for _, host := range indexerHosts(idx) {
		// A host belongs to exactly one tracker. When two indexers in the
		// same run claim it, the first wins and keeps it: reassigning on
		// every sync would flip thousands of torrents' attribution back
		// and forth. A genuine move still works, because this only guards
		// conflicts *within* a run.
		if owner, taken := claimedHost[host]; taken && owner != idx.ID {
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"announce host %q is claimed by more than one indexer; keeping the first",
				host))
			continue
		}
		if err := s.store.AddTrackerHost(ctx, trackerID, host); err != nil {
			return fmt.Errorf("saving host %s: %w", host, err)
		}
		claimedHost[host] = idx.ID
		res.Hosts++
	}

	var flat []prowlarr.FlatCategory
	prowlarr.FlattenCategories(idx.Capabilities.Categories, 0, &flat)
	cats := make([]model.Category, 0, len(flat))
	for _, f := range flat {
		cats = append(cats, model.Category{
			ID:      f.ID,
			Newznab: prowlarr.NewznabID(f.ID, f.Parent),
			Name:    f.Name,
			Parent:  f.Parent,
		})
	}
	if err := s.store.ReplaceCategories(ctx, trackerID, cats); err != nil {
		return fmt.Errorf("saving categories for %s: %w", slug, err)
	}
	res.Categories += len(cats)
	return nil
}

// Slug derives a stable local key for an indexer. The definition name is
// preferred because it survives a tracker rebranding, which keeps its
// policy attached.
func Slug(idx prowlarr.Indexer) string {
	base := idx.DefinitionName
	if strings.TrimSpace(base) == "" {
		base = idx.Name
	}
	return Slugify(base)
}

// Slugify lowercases and reduces a name to a stable key.
func Slugify(s string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// indexerHosts collects the hosts Prowlarr knows for an indexer. Announce
// hosts often differ from site hosts, so observed announce hosts are
// merged in separately by attribution.
func indexerHosts(idx prowlarr.Indexer) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		h := store.HostFromAnnounce(raw)
		if h == "" {
			h = store.NormaliseHost(raw) // not a URL; maybe a bare host
		}
		if h == "" {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	for _, u := range idx.IndexerUrls {
		add(u)
	}
	add(idx.BaseURLField())
	return out
}

// ── Search ───────────────────────────────────────────────────────────────

// SearchRequest is the API-facing search, before scoping is resolved.
type SearchRequest struct {
	Query      string
	Trackers   []string // tracker slugs
	Categories []int64
	Type       string
	Limit      int
}

// LocalInfo is what the mirror knows about a release.
type LocalInfo struct {
	PresentOn          []int64 `json:"present_on"`
	CrossSeedCandidate bool    `json:"cross_seed_candidate"`
	CandidateOn        []int64 `json:"candidate_on,omitempty"`
}

// Item is one annotated search result.
type Item struct {
	GUID         string           `json:"guid"`
	Title        string           `json:"title"`
	Tracker      model.TrackerRef `json:"tracker"`
	Categories   []model.Category `json:"categories,omitempty"`
	Size         int64            `json:"size"`
	Seeders      int              `json:"seeders"`
	Leechers     int              `json:"leechers"`
	Grabs        int              `json:"grabs"`
	PublishedAt  int64            `json:"published_at"`
	InfoHash     string           `json:"infohash,omitempty"`
	InfoURL      string           `json:"info_url,omitempty"`
	Flags        []string         `json:"flags,omitempty"`
	Downloadable bool             `json:"downloadable"`
	Local        LocalInfo        `json:"local"`
}

// IndexerError reports one indexer that failed during a search. A dead
// tracker must not blank the page.
type IndexerError struct {
	Tracker string `json:"tracker"`
	Error   string `json:"error"`
}

// Result is an annotated search response.
type Result struct {
	Items           []Item         `json:"items"`
	IndexersQueried int            `json:"indexers_queried"`
	IndexersFailed  []IndexerError `json:"indexers_failed"`
}

// Search queries Prowlarr and annotates the results against the mirror.
// The annotation is what this adds over Prowlarr's own search page:
// "already on seedbox-nl", "cross-seed candidate".
func (s *Service) Search(ctx context.Context, req SearchRequest) (Result, error) {
	var res Result

	if strings.TrimSpace(req.Query) == "" && len(req.Categories) == 0 {
		return res, errors.New("a search needs a query or a category")
	}

	key := cacheKey(req)
	s.mu.Lock()
	if hit, ok := s.searches[key]; ok && time.Since(hit.at) < searchTTL {
		s.mu.Unlock()
		return hit.result, nil
	}
	s.mu.Unlock()

	c, err := s.client(ctx)
	if err != nil {
		return res, err
	}

	indexerIDs, bySlug, err := s.resolveIndexers(ctx, req.Trackers)
	if err != nil {
		return res, err
	}

	start := time.Now()
	releases, err := c.Search(ctx, prowlarr.SearchRequest{
		Query:      req.Query,
		IndexerIDs: indexerIDs,
		Categories: req.Categories,
		Type:       req.Type,
		Limit:      req.Limit,
	})
	metrics.ProwlarrSearchDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.ProwlarrSearch.WithLabelValues("error").Inc()
		metrics.ProwlarrUp.Set(0)
		return res, err
	}
	metrics.ProwlarrSearch.WithLabelValues("ok").Inc()
	metrics.ProwlarrUp.Set(1)

	res.IndexersQueried = len(indexerIDs)
	if res.IndexersQueried == 0 {
		res.IndexersQueried = len(bySlug)
	}

	byProwlarrID := map[int64]model.Tracker{}
	for _, k := range bySlug {
		byProwlarrID[k.ProwlarrID] = k
	}

	now := time.Now()
	s.mu.Lock()
	for _, r := range releases {
		s.releases[r.GUID] = cachedRelease{release: r, at: now}
	}
	s.mu.Unlock()

	for _, r := range releases {
		item := Item{
			GUID:         r.GUID,
			Title:        r.Title,
			Size:         r.Size,
			Seeders:      r.Seeders,
			Leechers:     r.Leechers,
			Grabs:        r.Grabs,
			PublishedAt:  r.PublishedAt(),
			InfoHash:     strings.ToLower(r.InfoHash),
			InfoURL:      r.InfoURL,
			Flags:        r.IndexerFlags,
			Downloadable: r.DownloadURL != "" || r.MagnetURL != "",
		}
		if k, ok := byProwlarrID[r.IndexerID]; ok {
			item.Tracker = model.TrackerRef{Slug: k.Slug, Name: k.Name}
		} else {
			item.Tracker = model.TrackerRef{Slug: Slugify(r.Indexer), Name: r.Indexer}
		}
		for _, cat := range r.Categories {
			item.Categories = append(item.Categories, model.Category{ID: cat.ID, Name: cat.Name})
		}
		local, err := s.annotate(ctx, r)
		if err != nil {
			s.log.Debug().Err(err).Msg("annotating release")
		}
		item.Local = local
		res.Items = append(res.Items, item)
	}

	s.mu.Lock()
	s.searches[key] = cachedSearch{result: res, at: now}
	s.pruneCaches(now)
	s.mu.Unlock()

	return res, nil
}

// annotate marks a release that is already present, or whose content looks
// like something already seeded from another tracker.
func (s *Service) annotate(ctx context.Context, r prowlarr.Release) (LocalInfo, error) {
	info := LocalInfo{PresentOn: []int64{}}

	if r.InfoHash != "" {
		instances, err := s.store.CrossSeedInstances(ctx, strings.ToLower(r.InfoHash))
		if err != nil {
			return info, err
		}
		if instances != nil {
			info.PresentOn = instances
		}
	}
	if len(info.PresentOn) > 0 || r.Size <= 0 {
		return info, nil
	}

	// Same content, different infohash: exact size, then a normalised name
	// comparison. This is a prompt for the operator, never an automatic
	// action — getting it wrong re-downloads terabytes.
	candidates, err := s.store.FindBySize(ctx, r.Size)
	if err != nil {
		return info, err
	}
	want := NormaliseRelease(r.Title)
	for _, t := range candidates {
		if NormaliseRelease(t.Name) == want {
			info.CrossSeedCandidate = true
			info.CandidateOn = append(info.CandidateOn, t.Instance)
		}
	}
	return info, nil
}

// NormaliseRelease reduces a release name to a comparable form, so
// "Some.Release-GRP" and "Some Release GRP" match.
func NormaliseRelease(name string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastSpace = false
		default:
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func (s *Service) resolveIndexers(ctx context.Context, slugs []string) ([]int64, map[string]model.Tracker, error) {
	trackers, err := s.store.ListTrackers(ctx)
	if err != nil {
		return nil, nil, err
	}
	bySlug := map[string]model.Tracker{}
	for _, k := range trackers {
		if k.ProwlarrID != 0 {
			bySlug[k.Slug] = k
		}
	}
	var ids []int64
	for _, slug := range slugs {
		if k, ok := bySlug[slug]; ok {
			ids = append(ids, k.ProwlarrID)
		}
	}
	return ids, bySlug, nil
}

// Release resolves a guid from a recent search, which is how a grab finds
// the download URL without that URL ever reaching the browser: it embeds
// the tracker passkey.
func (s *Service) Release(guid string) (prowlarr.Release, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hit, ok := s.releases[guid]
	if !ok || time.Since(hit.at) > releaseTTL {
		return prowlarr.Release{}, false
	}
	return hit.release, true
}

// Fetch downloads a release's .torrent bytes server-side.
func (s *Service) Fetch(ctx context.Context, r prowlarr.Release) ([]byte, error) {
	c, err := s.client(ctx)
	if err != nil {
		return nil, err
	}
	return c.Download(ctx, r.DownloadURL)
}

func (s *Service) pruneCaches(now time.Time) {
	for k, v := range s.searches {
		if now.Sub(v.at) > searchTTL {
			delete(s.searches, k)
		}
	}
	for k, v := range s.releases {
		if now.Sub(v.at) > releaseTTL {
			delete(s.releases, k)
		}
	}
}

func cacheKey(req SearchRequest) string {
	v := url.Values{}
	v.Set("q", req.Query)
	v.Set("type", req.Type)
	for _, t := range req.Trackers {
		v.Add("t", t)
	}
	for _, c := range req.Categories {
		v.Add("c", fmt.Sprint(c))
	}
	return v.Encode()
}
