package upload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/store"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

// ErrValidation marks a request the operator can fix.
var ErrValidation = errors.New("validation")

// Service assembles prepared uploads.
type Service struct {
	store   *store.Store
	clients *qbit.Pool
	timeout time.Duration
	version string
	log     zerolog.Logger
}

// New returns a service.
func New(st *store.Store, clients *qbit.Pool, timeout time.Duration, version string, log zerolog.Logger) *Service {
	return &Service{
		store:   st,
		clients: clients,
		timeout: timeout,
		version: version,
		log:     log.With().Str("component", "upload").Logger(),
	}
}

// Request asks for one prepared upload.
type Request struct {
	LayoutKey string
	Tracker   string
	// Source optionally picks which member to build the .torrent from.
	// Left empty, the service picks a reachable one.
	Source *model.TorrentRef
	Draft  model.ContentDraft
	// Category is the tracker-native category id, as a string so an empty
	// value is distinguishable from zero.
	Category  string
	SaveDraft bool
}

// TorrentInfo describes the .torrent that will be handed over.
type TorrentInfo struct {
	Filename    string `json:"filename"`
	SizeBytes   int    `json:"size_bytes"`
	InfoHash    string `json:"infohash"`
	PreviousID  string `json:"previous_infohash"`
	InfoChanged bool   `json:"infohash_changed"`
	SourceFlag  string `json:"source_flag,omitempty"`
	HasAnnounce bool   `json:"has_announce"`
}

// Result is everything the tracker's upload form needs.
type Result struct {
	Tracker     model.TrackerRef `json:"tracker"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Category    string           `json:"category,omitempty"`
	UploadURL   string           `json:"upload_url,omitempty"`
	Rules       string           `json:"rules,omitempty"`
	Torrent     TorrentInfo      `json:"torrent"`
	Source      model.TorrentRef `json:"source"`
	// Warnings are things worth knowing before submitting. They never
	// block: the operator knows their tracker better than this does.
	Warnings []string `json:"warnings"`
}

// Prepare builds everything but the bytes. The .torrent itself comes from
// Torrent, which is deterministic — the infohash reported here is the one
// that downloads.
func (s *Service) Prepare(ctx context.Context, req Request) (Result, error) {
	var out Result

	group, tracker, template, err := s.resolve(ctx, req)
	if err != nil {
		return out, err
	}
	out.Tracker = tracker
	out.UploadURL = template.UploadURL
	out.Rules = template.Rules

	source, data, meta, err := s.sourceTorrent(ctx, group, req.Source)
	if err != nil {
		return out, err
	}
	out.Source = source

	release := ReleaseFrom(meta, tracker)
	release.Category = req.Category
	release.MediaInfo = req.Draft.MediaInfo
	release.NFO = req.Draft.NFO
	release.Screenshots = req.Draft.Screenshots
	release.Notes = req.Draft.Notes
	for _, on := range group.On {
		release.From = append(release.From, on.Name)
	}

	// The title renders first so the description can refer to it.
	title := strings.TrimSpace(req.Draft.Title)
	if title == "" {
		title, err = Render("title", orDefault(template.TitleFormat, DefaultTitle), release)
		if err != nil {
			return out, fmt.Errorf("%w: %v", ErrValidation, err)
		}
	}
	release.Title = title
	out.Title = title

	out.Description, err = Render("description",
		orDefault(template.Description, DefaultDescription), release)
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	out.Category = req.Category

	rewritten, err := s.rewrite(data, template)
	if err != nil {
		return out, err
	}
	out.Torrent = TorrentInfo{
		Filename:    Filename(release.Name, tracker.Slug),
		SizeBytes:   len(rewritten.Data),
		InfoHash:    rewritten.InfoHash,
		PreviousID:  rewritten.PreviousInfoHash,
		InfoChanged: rewritten.InfoChanged,
		SourceFlag:  template.SourceFlag,
		HasAnnounce: template.AnnounceURL != "",
	}
	out.Warnings = warnings(group, template, out, req)

	if req.SaveDraft {
		draft := req.Draft
		draft.LayoutKey = req.LayoutKey
		draft.Title = req.Draft.Title
		if err := s.store.SaveContentDraft(ctx, draft); err != nil {
			return out, err
		}
	}
	return out, nil
}

// Torrent produces the .torrent bytes. It repeats the export rather than
// caching what Prepare built: a rewrite is deterministic, so the bytes are
// identical and there is no cache to go stale or grow.
func (s *Service) Torrent(ctx context.Context, req Request) ([]byte, string, error) {
	group, tracker, template, err := s.resolve(ctx, req)
	if err != nil {
		return nil, "", err
	}
	_, data, meta, err := s.sourceTorrent(ctx, group, req.Source)
	if err != nil {
		return nil, "", err
	}
	rewritten, err := s.rewrite(data, template)
	if err != nil {
		return nil, "", err
	}
	return rewritten.Data, Filename(meta.Name, tracker.Slug), nil
}

// resolve loads the group, the target tracker and its rules.
func (s *Service) resolve(ctx context.Context, req Request) (store.ContentGroupDetail, model.TrackerRef, model.UploadTemplate, error) {
	var (
		group    store.ContentGroupDetail
		tracker  model.TrackerRef
		template model.UploadTemplate
	)
	if strings.TrimSpace(req.LayoutKey) == "" || strings.TrimSpace(req.Tracker) == "" {
		return group, tracker, template, fmt.Errorf("%w: a group and a tracker are required", ErrValidation)
	}

	group, err := s.store.ContentGroup(ctx, req.LayoutKey)
	if err != nil {
		return group, tracker, template, err
	}
	k, err := s.store.GetTracker(ctx, req.Tracker)
	if err != nil {
		return group, tracker, template, err
	}
	tracker = model.TrackerRef{Slug: k.Slug, Name: k.Name}

	template, err = s.store.UploadTemplate(ctx, req.Tracker)
	if err != nil {
		return group, tracker, template, err
	}
	if !template.Enabled {
		return group, tracker, template,
			fmt.Errorf("%w: uploads to %s are turned off", ErrValidation, k.Name)
	}
	return group, tracker, template, nil
}

// sourceTorrent picks a member to build from and exports it.
//
// Preference order: what the caller asked for, then a member whose
// instance is actually reachable, then anything. A member on a down
// instance cannot be exported, and failing over is better than failing.
func (s *Service) sourceTorrent(ctx context.Context, group store.ContentGroupDetail, want *model.TorrentRef) (model.TorrentRef, []byte, torrentfile.Meta, error) {
	var (
		ref  model.TorrentRef
		meta torrentfile.Meta
	)
	if len(group.Torrents) == 0 {
		return ref, nil, meta, fmt.Errorf("%w: this group has no members to build from", ErrValidation)
	}

	candidates := make([]model.TorrentRef, 0, len(group.Torrents))
	if want != nil && want.Hash != "" {
		candidates = append(candidates, *want)
	}
	// Reachable instances first.
	var fallback []model.TorrentRef
	for _, m := range group.Torrents {
		if want != nil && m.Instance == want.Instance && m.Hash == want.Hash {
			continue
		}
		if m.Stale {
			fallback = append(fallback, m.Ref())
			continue
		}
		candidates = append(candidates, m.Ref())
	}
	candidates = append(candidates, fallback...)

	var lastErr error
	for _, candidate := range candidates {
		data, err := s.export(ctx, candidate)
		if err != nil {
			lastErr = err
			s.log.Debug().Err(err).Int64("instance", candidate.Instance).
				Msg("export failed; trying another member")
			continue
		}
		meta, err = torrentfile.ParseMeta(data)
		if err != nil {
			lastErr = err
			continue
		}
		return candidate, data, meta, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no member could be exported")
	}
	return ref, nil, meta, fmt.Errorf("exporting a source torrent: %w", lastErr)
}

func (s *Service) export(ctx context.Context, ref model.TorrentRef) ([]byte, error) {
	in, err := s.store.GetInstance(ctx, ref.Instance)
	if err != nil {
		return nil, err
	}
	if in.Undecryptable {
		return nil, fmt.Errorf("%s: stored password cannot be decrypted", in.Name)
	}
	client, err := s.clients.Get(in.ID, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       s.timeout,
	})
	if err != nil {
		return nil, err
	}
	exportCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return client.Export(exportCtx, ref.Hash)
}

func (s *Service) rewrite(data []byte, template model.UploadTemplate) (torrentfile.Rewritten, error) {
	opt := torrentfile.RewriteOptions{
		Source:    template.SourceFlag,
		Comment:   "",
		CreatedBy: "torrent-manager " + s.version,
	}
	if template.AnnounceURL != "" {
		opt.Announce = []string{template.AnnounceURL}
	}
	if template.SetPrivate {
		private := true
		opt.Private = &private
	}
	// The source torrent's own bytes are what gets rewritten. Re-encoding
	// a parsed Meta would not reproduce the original info dictionary, and
	// the whole point of the splice is that it does.
	return torrentfile.Rewrite(data, opt)
}

// warnings collects what is worth saying before someone submits. None of
// them block: the operator knows their tracker better than this does.
func warnings(group store.ContentGroupDetail, template model.UploadTemplate, result Result, req Request) []string {
	var out []string

	if template.AnnounceURL == "" {
		out = append(out, "No announce URL stored for this tracker, so the .torrent has none. "+
			"Most trackers add their own on upload; if yours does not, paste your announce URL "+
			"into the tracker's upload settings here.")
	}
	if template.SourceFlag == "" {
		out = append(out, "No source flag set, so the infohash is unchanged. Trackers that "+
			"require a unique infohash will reject this.")
	}
	if template.MinDescription > 0 && len(result.Description) < template.MinDescription {
		out = append(out, fmt.Sprintf(
			"The description is %d characters; this tracker wants at least %d.",
			len(result.Description), template.MinDescription))
	}
	if req.Draft.MediaInfo == "" {
		out = append(out, "No mediainfo. Most private trackers require it, and this tool "+
			"cannot generate it — it never reads your files.")
	}
	if req.Category == "" {
		out = append(out, "No category chosen.")
	}
	if group.AttributionPending() {
		out = append(out, fmt.Sprintf(
			"%d copy/copies in this group have not been attributed yet, so \"missing from\" "+
				"may be wrong — this tracker might already have it.", group.Unattributed))
	}
	if !group.Verified && group.Hashes > 1 {
		out = append(out, "The copies of this content could not be proven byte-identical "+
			"(different piece lengths). The file layout matches, but check before uploading.")
	}
	if len(group.Related) > 0 {
		out = append(out, fmt.Sprintf(
			"%d related release(s) differ slightly from this one — an extra file, a resized "+
				"one. Make sure you are uploading the version you mean.", len(group.Related)))
	}
	return out
}

// Filename names the .torrent handed over, scoped by tracker so two
// prepared uploads of one release do not overwrite each other.
func Filename(name, trackerSlug string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('.')
		}
	}
	base := strings.Trim(b.String(), ".")
	if base == "" {
		base = "release"
	}
	if len(base) > 120 {
		base = base[:120]
	}
	return base + "." + trackerSlug + ".torrent"
}
