package action

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/prowlarr"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

// Releases is the part of the indexer service an add needs. Keeping it an
// interface here means the dispatcher does not depend on Prowlarr being
// configured, or on that package at all for the common case.
type Releases interface {
	Release(guid string) (prowlarr.Release, bool)
	Fetch(ctx context.Context, r prowlarr.Release) ([]byte, error)
}

// AddRequest adds torrents to exactly one instance. Unlike every other
// action this is not a fan-out: it targets one instance, may carry
// uploads, and may name Prowlarr releases to fetch server-side.
type AddRequest struct {
	Instance     int64
	Files        []qbit.NamedFile
	Magnets      []string
	ReleaseGUIDs []string
	Category     string
	Tags         []string
	SavePath     string
	Paused       bool
	SkipChecking bool
	SequentialDL bool
	FirstLast    bool
	Limits       qbit.Limits
	Actor        string
}

// AddedItem is one torrent the request dealt with.
type AddedItem struct {
	Hash     string  `json:"hash,omitempty"`
	Name     string  `json:"name,omitempty"`
	Source   string  `json:"source"` // file | magnet | release
	Instance []int64 `json:"present_on,omitempty"`
}

// AddFailure is one item that could not be added.
type AddFailure struct {
	Name   string `json:"name,omitempty"`
	Source string `json:"source"`
	Error  string `json:"error"`
}

// AddResult reports each item separately: a hash already present on the
// target is a duplicate, not an error.
type AddResult struct {
	Added      []AddedItem  `json:"added"`
	Duplicates []AddedItem  `json:"duplicates"`
	Failed     []AddFailure `json:"failed"`
}

// Add uploads torrents to one instance.
func (d *Dispatcher) Add(ctx context.Context, releases Releases, req AddRequest) (AddResult, error) {
	start := time.Now()
	var res AddResult

	if len(req.Files) == 0 && len(req.Magnets) == 0 && len(req.ReleaseGUIDs) == 0 {
		return res, fmt.Errorf("%w: nothing to add", ErrValidation)
	}

	in, err := d.store.GetInstance(ctx, req.Instance)
	if err != nil {
		return res, fmt.Errorf("%w: target instance: %w", ErrValidation, err)
	}
	if in.Undecryptable {
		return res, errors.New("stored password cannot be decrypted")
	}

	// Validate the save path before fetching anything from a tracker.
	if req.SavePath != "" && len(in.AllowedPaths) > 0 && !allowedPath(req.SavePath, in.AllowedPaths) {
		return res, fmt.Errorf("%w: %s does not allow %q (allowed: %s)",
			ErrPathNotAllowed, in.Name, req.SavePath, strings.Join(in.AllowedPaths, ", "))
	}

	client, err := d.client(in)
	if err != nil {
		return res, err
	}

	ctx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()

	files := make([]qbit.NamedFile, 0, len(req.Files)+len(req.ReleaseGUIDs))
	magnets := make([]string, 0, len(req.Magnets))

	// Uploaded files: identify each so duplicates can be reported and the
	// audit log can name what was added.
	for _, f := range req.Files {
		info, err := torrentfile.Parse(f.Data)
		if err != nil {
			res.Failed = append(res.Failed, AddFailure{
				Name: f.Name, Source: "file", Error: err.Error()})
			continue
		}
		name := info.Name
		if name == "" {
			name = f.Name
		}
		if dup, on := d.duplicate(ctx, req.Instance, info.InfoHash); dup {
			res.Duplicates = append(res.Duplicates, AddedItem{
				Hash: info.InfoHash, Name: name, Source: "file", Instance: on})
			continue
		}
		files = append(files, f)
		res.Added = append(res.Added, AddedItem{Hash: info.InfoHash, Name: name, Source: "file"})
	}

	// Magnet links: the infohash is in the URI, so duplicates are cheap to
	// spot without contacting anything.
	for _, m := range req.Magnets {
		hash := magnetHash(m)
		if hash != "" {
			if dup, on := d.duplicate(ctx, req.Instance, hash); dup {
				res.Duplicates = append(res.Duplicates, AddedItem{
					Hash: hash, Name: magnetName(m), Source: "magnet", Instance: on})
				continue
			}
		}
		magnets = append(magnets, m)
		res.Added = append(res.Added, AddedItem{Hash: hash, Name: magnetName(m), Source: "magnet"})
	}

	// Prowlarr releases: fetched server-side, because the download URL
	// embeds the tracker passkey and must never reach the browser.
	for _, guid := range req.ReleaseGUIDs {
		if releases == nil {
			res.Failed = append(res.Failed, AddFailure{
				Source: "release", Error: "prowlarr is not configured"})
			continue
		}
		rel, ok := releases.Release(guid)
		if !ok {
			res.Failed = append(res.Failed, AddFailure{
				Source: "release",
				Error:  "release is no longer in the search cache; search again",
			})
			continue
		}
		if hash := strings.ToLower(rel.InfoHash); hash != "" {
			if dup, on := d.duplicate(ctx, req.Instance, hash); dup {
				res.Duplicates = append(res.Duplicates, AddedItem{
					Hash: hash, Name: rel.Title, Source: "release", Instance: on})
				continue
			}
		}
		if rel.DownloadURL == "" && rel.MagnetURL != "" {
			magnets = append(magnets, rel.MagnetURL)
			res.Added = append(res.Added, AddedItem{
				Hash: strings.ToLower(rel.InfoHash), Name: rel.Title, Source: "release"})
			continue
		}
		data, err := releases.Fetch(ctx, rel)
		if err != nil {
			res.Failed = append(res.Failed, AddFailure{
				Name: rel.Title, Source: "release", Error: err.Error()})
			continue
		}
		name := rel.Title
		hash := strings.ToLower(rel.InfoHash)
		if info, err := torrentfile.Parse(data); err == nil {
			if hash == "" {
				hash = info.InfoHash
			}
			if dup, on := d.duplicate(ctx, req.Instance, info.InfoHash); dup {
				res.Duplicates = append(res.Duplicates, AddedItem{
					Hash: info.InfoHash, Name: name, Source: "release", Instance: on})
				continue
			}
		}
		files = append(files, qbit.NamedFile{Name: sanitiseFilename(rel.Title) + ".torrent", Data: data})
		res.Added = append(res.Added, AddedItem{Hash: hash, Name: name, Source: "release"})
	}

	if len(files) == 0 && len(magnets) == 0 {
		d.auditAdd(ctx, req, res, start, nil)
		return res, nil
	}

	err = client.Add(ctx, qbit.AddOptions{
		Files:          files,
		URLs:           magnets,
		SavePath:       req.SavePath,
		Category:       req.Category,
		Tags:           req.Tags,
		Paused:         req.Paused,
		SkipChecking:   req.SkipChecking,
		SequentialDL:   req.SequentialDL,
		FirstLastPiece: req.FirstLast,
		Limits:         req.Limits,
	})
	if err != nil {
		// The instance rejected the batch, so nothing was added: move the
		// optimistic entries over to failures rather than reporting a
		// success that did not happen.
		for _, item := range res.Added {
			res.Failed = append(res.Failed, AddFailure{
				Name: item.Name, Source: item.Source, Error: err.Error()})
		}
		res.Added = nil
		d.auditAdd(ctx, req, res, start, err)
		return res, nil
	}

	d.auditAdd(ctx, req, res, start, nil)
	return res, nil
}

// duplicate reports whether a hash is already on the target instance, and
// which instances hold it. A hash on a *different* instance is not a
// duplicate: that is a cross-seed, and the UI offers it as one.
func (d *Dispatcher) duplicate(ctx context.Context, instance int64, hash string) (bool, []int64) {
	if hash == "" {
		return false, nil
	}
	on, err := d.store.CrossSeedInstances(ctx, hash)
	if err != nil {
		d.log.Debug().Err(err).Msg("checking for duplicate")
		return false, nil
	}
	for _, id := range on {
		if id == instance {
			return true, on
		}
	}
	return false, on
}

func (d *Dispatcher) auditAdd(ctx context.Context, req AddRequest, res AddResult, start time.Time, failure error) {
	outcome := "ok"
	switch {
	case failure != nil, len(res.Added) == 0 && len(res.Failed) > 0:
		outcome = "error"
	case len(res.Failed) > 0:
		outcome = "partial"
	}
	names := make([]string, 0, len(res.Added))
	targets := make([]model.TorrentRef, 0, len(res.Added))
	for _, a := range res.Added {
		names = append(names, a.Name)
		if a.Hash != "" {
			targets = append(targets, model.TorrentRef{Instance: req.Instance, Hash: a.Hash})
		}
	}
	detail := strings.Join(names, ", ")
	if failure != nil {
		detail = failure.Error()
	}

	entry := model.AuditEntry{
		Actor:      actorOrDefault(req.Actor),
		Action:     "add",
		Instance:   req.Instance,
		Targets:    targets,
		Params:     fmt.Sprintf(`{"category":%q,"save_path":%q,"tags":%q}`, req.Category, req.SavePath, strings.Join(req.Tags, ",")),
		Outcome:    outcome,
		Detail:     detail,
		DurationMS: time.Since(start).Milliseconds(),
	}
	if err := d.store.WriteAudit(ctx, entry); err != nil {
		d.log.Error().Err(err).Msg("writing audit entry")
	}
	d.log.Info().
		Int64("instance", req.Instance).
		Int("added", len(res.Added)).
		Int("duplicates", len(res.Duplicates)).
		Int("failed", len(res.Failed)).
		Str("outcome", outcome).
		Msg("torrents added")
}

// magnetHash pulls the v1 infohash out of a magnet URI.
func magnetHash(magnet string) string {
	u, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil {
		return ""
	}
	for _, xt := range u.Query()["xt"] {
		const prefix = "urn:btih:"
		if !strings.HasPrefix(xt, prefix) {
			continue
		}
		h := strings.ToLower(strings.TrimPrefix(xt, prefix))
		if len(h) == 40 {
			return h
		}
		// A 32-character value is base32; qBittorrent understands it, but
		// it cannot be compared against the hex the mirror stores.
		return ""
	}
	return ""
}

// magnetName reads the display name of a magnet, for the report.
func magnetName(magnet string) string {
	u, err := url.Parse(strings.TrimSpace(magnet))
	if err != nil {
		return ""
	}
	return u.Query().Get("dn")
}

// sanitiseFilename makes a release title safe as a multipart filename.
func sanitiseFilename(s string) string {
	if s == "" {
		return "release"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}
