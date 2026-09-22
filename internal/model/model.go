// Package model holds the plain data structures shared between layers.
// It imports nothing else from this project, on purpose: everything may
// depend on it, and it may depend on nothing.
package model

import "time"

// Instance states, as tracked by the poller.
const (
	InstanceUnknown      = "unknown"
	InstanceOK           = "ok"
	InstanceUnreachable  = "unreachable"
	InstanceUnauthorised = "unauthorised"
)

// Risk states, computed by the policy evaluator.
const (
	RiskNone     = "none"
	RiskWatch    = "watch"
	RiskAtRisk   = "at_risk"
	RiskBreached = "breached"
)

// Instance is one qBittorrent server.
type Instance struct {
	ID            int64         `json:"id"`
	Name          string        `json:"name"`
	BaseURL       string        `json:"base_url"`
	Username      string        `json:"username"`
	Password      string        `json:"-"`
	Enabled       bool          `json:"enabled"`
	PollInterval  time.Duration `json:"-"`
	AllowedPaths  []string      `json:"allowed_paths"`
	TLSSkipVerify bool          `json:"tls_skip_verify"`

	// Runtime status, owned by the poller.
	State      string `json:"state"`
	LastError  string `json:"last_error,omitempty"`
	LastOKAt   int64  `json:"last_ok_at,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	AppVersion string `json:"app_version,omitempty"`

	// Aggregates, filled by list queries.
	Torrents  int64 `json:"torrents"`
	SizeBytes int64 `json:"size_bytes"`
	UpSpeed   int64 `json:"up_speed"`
	DlSpeed   int64 `json:"dl_speed"`

	// Secrets that failed to decrypt leave the instance usable in the UI
	// but unpollable; see configuration.md.
	Undecryptable bool `json:"undecryptable,omitempty"`
}

// PollEvery returns the effective poll interval, falling back to def.
func (i Instance) PollEvery(def time.Duration) time.Duration {
	if i.PollInterval > 0 {
		return i.PollInterval
	}
	return def
}

// TorrentRef identifies a torrent. The pair is the identity: the same
// infohash on two instances is a cross-seed, not a duplicate.
type TorrentRef struct {
	Instance int64  `json:"instance"`
	Hash     string `json:"hash"`
}

// TrackerRef is the tracker summary embedded in a torrent row.
type TrackerRef struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Message string `json:"message,omitempty"`
}

// Torrent is a torrent as it exists on one instance.
type Torrent struct {
	Instance     int64       `json:"instance"`
	InstanceName string      `json:"instance_name"`
	Hash         string      `json:"hash"`
	HashV2       string      `json:"hash_v2,omitempty"`
	Name         string      `json:"name"`
	Size         int64       `json:"size"`
	Progress     float64     `json:"progress"`
	State        string      `json:"state"`
	StateGroup   string      `json:"state_group"`
	DlSpeed      int64       `json:"dl_speed"`
	UpSpeed      int64       `json:"up_speed"`
	Downloaded   int64       `json:"downloaded"`
	Uploaded     int64       `json:"uploaded"`
	Ratio        float64     `json:"ratio"`
	ETA          int64       `json:"eta,omitempty"`
	AddedOn      int64       `json:"added_on"`
	CompletionOn int64       `json:"completion_on,omitempty"`
	SeedingTime  int64       `json:"seeding_time"`
	Category     string      `json:"category"`
	Tags         []string    `json:"tags"`
	SavePath     string      `json:"save_path"`
	Tracker      *TrackerRef `json:"tracker,omitempty"`
	Risk         string      `json:"risk"`
	RiskReason   string      `json:"risk_reason,omitempty"`
	Unregistered bool        `json:"unregistered"`
	CrossSeed    int         `json:"cross_seed_count"`
	// ContentKey groups torrents that carry the same content. Empty until
	// the content scan has looked at this torrent.
	ContentKey string `json:"content_key,omitempty"`
	Stale      bool   `json:"stale"`
	Note       string `json:"note,omitempty"`
}

// Ref returns the torrent's identity.
func (t Torrent) Ref() TorrentRef { return TorrentRef{Instance: t.Instance, Hash: t.Hash} }

// TorrentTracker is one announce entry of a torrent.
type TorrentTracker struct {
	URL     string `json:"url"` // passkey-stripped before it leaves the process
	Host    string `json:"host"`
	Status  int    `json:"status"`
	Message string `json:"message,omitempty"`
}

// Tracker is a site, identified by its announce hosts.
type Tracker struct {
	ID             int64    `json:"-"`
	Slug           string   `json:"slug"`
	Name           string   `json:"name"`
	SiteURL        string   `json:"site_url,omitempty"`
	ProwlarrID     int64    `json:"prowlarr_id,omitempty"`
	ProwlarrSynced bool     `json:"prowlarr_synced"`
	Hosts          []string `json:"hosts,omitempty"`
	Policy         *Policy  `json:"policy,omitempty"`

	// Aggregates.
	Torrents  int64 `json:"torrents"`
	SizeBytes int64 `json:"size_bytes"`
	Uploaded  int64 `json:"uploaded"`
	AtRisk    int64 `json:"at_risk"`
	Breached  int64 `json:"breached"`
}

// Policy is a tracker's locally-declared obligations. Every field is
// optional; nil means "no obligation tracked".
type Policy struct {
	MinSeedTime *int64   `json:"min_seed_time,omitempty"` // seconds
	MinRatio    *float64 `json:"min_ratio,omitempty"`
	HNRWindow   *int64   `json:"hnr_window,omitempty"` // seconds
	TargetRatio *float64 `json:"target_ratio,omitempty"`
	MaxActive   *int64   `json:"max_active,omitempty"`
	RequireBoth bool     `json:"require_both"`
	Notes       string   `json:"notes,omitempty"`
}

// Tracked reports whether the policy declares any obligation at all.
func (p *Policy) Tracked() bool {
	return p != nil && (p.MinSeedTime != nil || p.MinRatio != nil)
}

// Category is one entry of a tracker's taxonomy, from Prowlarr.
type Category struct {
	ID      int64  `json:"id"`
	Newznab int64  `json:"newznab,omitempty"`
	Name    string `json:"name"`
	Parent  int64  `json:"parent,omitempty"`
}

// Sample is one point of a torrent's history.
type Sample struct {
	Bucket     int64   `json:"t"`
	Uploaded   int64   `json:"uploaded"`
	Downloaded int64   `json:"downloaded"`
	Ratio      float64 `json:"ratio"`
	UpSpeed    int64   `json:"up_speed"`
}

// AuditEntry records one write action.
type AuditEntry struct {
	ID         int64        `json:"id"`
	At         int64        `json:"at"`
	Actor      string       `json:"actor"`
	Action     string       `json:"action"`
	Instance   int64        `json:"instance,omitempty"`
	Targets    []TorrentRef `json:"targets"`
	Params     string       `json:"params,omitempty"`
	Outcome    string       `json:"outcome"`
	Detail     string       `json:"detail,omitempty"`
	DurationMS int64        `json:"duration_ms"`
}

// Delta is what the poller produces and the SSE hub forwards. Changed
// entries carry only the fields that moved, plus the key.
type Delta struct {
	Changed []map[string]any `json:"changed,omitempty"`
	Removed []TorrentRef     `json:"removed,omitempty"`
}

// Empty reports whether the delta would tell a client nothing.
func (d Delta) Empty() bool { return len(d.Changed) == 0 && len(d.Removed) == 0 }

// StateGroup maps a qBittorrent state string to the coarse bucket used for
// filtering and metrics. The raw state is always kept alongside it.
func StateGroup(state string) string {
	switch state {
	case "downloading", "metaDL", "forcedDL", "allocating", "queuedDL", "stalledDL", "forcedMetaDL":
		return "downloading"
	case "uploading", "forcedUP", "stalledUP", "queuedUP":
		return "seeding"
	case "pausedDL", "pausedUP", "stoppedDL", "stoppedUP":
		return "paused"
	case "checkingDL", "checkingUP", "checkingResumeData", "moving":
		return "checking"
	case "error", "missingFiles", "unknown":
		return "errored"
	default:
		return "errored"
	}
}

// Active reports whether a state means the torrent is doing something a
// tracker would see.
func Active(state string) bool {
	switch StateGroup(state) {
	case "downloading", "seeding":
		return true
	}
	return false
}

// Content statuses, as stored in torrent_content.
const (
	// ContentOK means the identity was computed.
	ContentOK = "ok"
	// ContentRetry means a transient failure; try again later.
	ContentRetry = "retry"
	// ContentUnsupported means nothing retryable — a torrent with no file
	// list, or no piece hashes to digest. Retrying cannot change it.
	ContentUnsupported = "unsupported"
)

// Content is one torrent's content identity, keyed by infohash because
// that is what it is a property of.
type Content struct {
	InfoHash    string `json:"infohash"`
	Status      string `json:"status"`
	Algo        int    `json:"algo"`
	LayoutKey   string `json:"layout_key,omitempty"`
	LooseKey    string `json:"loose_key,omitempty"`
	PieceDigest string `json:"piece_digest,omitempty"`
	PieceLength int64  `json:"piece_length,omitempty"`
	FileCount   int    `json:"file_count"`
	ContentSize int64  `json:"content_size"`
	Private     bool   `json:"private"`
	BaseName    string `json:"base_name,omitempty"`
	Attempts    int    `json:"attempts,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	ScannedAt   int64  `json:"scanned_at,omitempty"`
}

// ContentGroup is a set of torrents that carry the same content.
type ContentGroup struct {
	Key         string `json:"key"`
	SampleName  string `json:"sample_name"`
	ContentSize int64  `json:"content_size"`
	FileCount   int    `json:"file_count"`

	// Members counts (instance, infohash) pairs; Hashes counts distinct
	// infohashes. They differ when the same torrent sits on two instances.
	Members int `json:"members"`
	Hashes  int `json:"hashes"`

	// Variants is how many distinct piece digests the group holds. One
	// means every member is proven byte-identical. More than one means at
	// least one member could not be *proven* identical — usually a
	// different piece length — which is not the same as being different.
	Variants int  `json:"variants"`
	Verified bool `json:"verified"`

	// Unattributed counts members whose announce list has not been fetched
	// yet. While it is non-zero the tracker sets below are incomplete, and
	// callers must not present "missing from" as an answer.
	Unattributed int `json:"unattributed"`

	On          []TrackerRef `json:"on"`
	MissingFrom []TrackerRef `json:"missing_from"`
}

// AttributionPending reports whether the tracker sets are still
// incomplete, in which case "missing from" would be confidently wrong.
func (g ContentGroup) AttributionPending() bool { return g.Unattributed > 0 }

// ContentMember is one torrent inside a group.
type ContentMember struct {
	Torrent

	PieceDigest string `json:"piece_digest,omitempty"`
	// Variant indexes the distinct piece digests within the group, so the
	// UI can say which members agree with which.
	Variant int `json:"variant"`
	// Verified means this member shares a piece digest with at least one
	// other member, which proves their content is byte-identical.
	Verified bool `json:"verified"`
}

// ScanState is the content scan's persisted progress.
type ScanState struct {
	Paused       bool   `json:"paused"`
	Sweep        int    `json:"sweep"`
	SweepStarted int64  `json:"sweep_started,omitempty"`
	LastRunAt    int64  `json:"last_run_at,omitempty"`
	ScannedTotal int64  `json:"scanned_total"`
	Cursor       string `json:"-"`
}

// UploadTemplate is one tracker's upload rules.
//
// It is data, not code: each tracker's requirements differ, and encoding
// them as a form an operator fills in once means a new tracker never needs
// a release. Nothing here logs into anything — the tool prepares an upload
// and hands it over.
type UploadTemplate struct {
	TrackerSlug string `json:"tracker"`
	Enabled     bool   `json:"enabled"`

	TitleFormat string `json:"title_format"`
	Description string `json:"description"`

	SourceFlag string `json:"source_flag"`
	SetPrivate bool   `json:"set_private"`

	// AnnounceURL carries a passkey, so it is encrypted at rest and never
	// serialised. AnnounceSet says whether one is stored.
	AnnounceURL   string `json:"-"`
	AnnounceSet   bool   `json:"announce_set"`
	Undecryptable bool   `json:"undecryptable,omitempty"`

	MinDescription  int    `json:"min_description"`
	DefaultCategory int64  `json:"default_category,omitempty"`
	UploadURL       string `json:"upload_url,omitempty"`
	Rules           string `json:"rules,omitempty"`
	UpdatedAt       int64  `json:"updated_at,omitempty"`
}

// ContentDraft is what was typed about a release last time.
//
// It is keyed by content, not by tracker: mediainfo and screenshots
// describe the release itself, so the second upload of the same release
// elsewhere should not ask for them again.
type ContentDraft struct {
	LayoutKey   string `json:"layout_key"`
	Title       string `json:"title"`
	MediaInfo   string `json:"mediainfo"`
	NFO         string `json:"nfo"`
	Screenshots string `json:"screenshots"`
	Notes       string `json:"notes"`
	UpdatedAt   int64  `json:"updated_at,omitempty"`
}

// Empty reports whether a draft holds nothing worth remembering.
func (d ContentDraft) Empty() bool {
	return d.Title == "" && d.MediaInfo == "" && d.NFO == "" &&
		d.Screenshots == "" && d.Notes == ""
}
