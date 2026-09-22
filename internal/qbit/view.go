package qbit

import "strings"

// View is one instance's full torrent state, maintained by merging the
// partial updates qBittorrent's sync endpoint returns. Holding it here is
// what lets the store receive complete rows and never read-modify-write.
type View struct {
	raw map[string]map[string]any
	rid int64
}

// NewView returns an empty view, which asks for a full update on first use.
func NewView() *View { return &View{raw: map[string]map[string]any{}} }

// RID returns the request id to send on the next sync.
func (v *View) RID() int64 { return v.rid }

// Reset forgets everything, forcing a full resync. Used after a transport
// failure, where the instance's own delta buffer may have moved on.
func (v *View) Reset() {
	v.raw = map[string]map[string]any{}
	v.rid = 0
}

// Len reports how many torrents the view holds.
func (v *View) Len() int { return len(v.raw) }

// Apply merges a sync payload. It returns the hashes whose fields moved,
// the raw changed fields per hash (for building an SSE delta that carries
// only what actually changed), and the hashes that disappeared.
func (v *View) Apply(md *MainData) (changed map[string]map[string]any, removed []string) {
	if md.FullUpdate {
		// A full update is authoritative: anything absent from it is gone.
		old := v.raw
		v.raw = map[string]map[string]any{}
		changed = map[string]map[string]any{}
		for hash, fields := range md.Torrents {
			merged := make(map[string]any, len(fields))
			for k, val := range fields {
				merged[k] = val
			}
			v.raw[hash] = merged
			changed[hash] = fields
		}
		for hash := range old {
			if _, still := v.raw[hash]; !still {
				removed = append(removed, hash)
			}
		}
		v.rid = md.RID
		return changed, removed
	}

	changed = map[string]map[string]any{}
	for hash, fields := range md.Torrents {
		cur, ok := v.raw[hash]
		if !ok {
			cur = map[string]any{}
			v.raw[hash] = cur
		}
		delta := map[string]any{}
		for k, val := range fields {
			if prev, had := cur[k]; had && sameScalar(prev, val) {
				continue
			}
			cur[k] = val
			delta[k] = val
		}
		if len(delta) > 0 || !ok {
			changed[hash] = delta
		}
	}
	for _, hash := range md.TorrentsRemoved {
		if _, had := v.raw[hash]; had {
			delete(v.raw, hash)
			removed = append(removed, hash)
		}
	}
	v.rid = md.RID
	return changed, removed
}

// sameScalar compares two decoded JSON values cheaply. Anything that is
// not a scalar is treated as changed, which is safe: it only costs an
// extra field in a delta.
func sameScalar(a, b any) bool {
	switch av := a.(type) {
	case float64:
		bv, ok := b.(float64)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case nil:
		return b == nil
	}
	return false
}

// Torrent is the typed snapshot of one entry in the view.
type Torrent struct {
	Hash         string
	HashV2       string
	Name         string
	Size         int64
	Progress     float64
	State        string
	DlSpeed      int64
	UpSpeed      int64
	Downloaded   int64
	Uploaded     int64
	Ratio        float64
	ETA          int64
	AddedOn      int64
	CompletionOn int64
	SeedingTime  int64
	Category     string
	Tags         []string
	SavePath     string
	TrackerURL   string
}

// Torrent returns a typed snapshot for a hash.
func (v *View) Torrent(hash string) (Torrent, bool) {
	f, ok := v.raw[hash]
	if !ok {
		return Torrent{}, false
	}
	return torrentFrom(hash, f), true
}

// Hashes returns every hash in the view.
func (v *View) Hashes() []string {
	out := make([]string, 0, len(v.raw))
	for h := range v.raw {
		out = append(out, h)
	}
	return out
}

// All returns typed snapshots of everything in the view.
func (v *View) All() []Torrent {
	out := make([]Torrent, 0, len(v.raw))
	for h, f := range v.raw {
		out = append(out, torrentFrom(h, f))
	}
	return out
}

func torrentFrom(hash string, f map[string]any) Torrent {
	t := Torrent{
		Hash:         firstStr(f, "infohash_v1", "hash"),
		HashV2:       str(f, "infohash_v2"),
		Name:         str(f, "name"),
		Size:         num(f, "size"),
		Progress:     float(f, "progress"),
		State:        str(f, "state"),
		DlSpeed:      num(f, "dlspeed"),
		UpSpeed:      num(f, "upspeed"),
		Downloaded:   num(f, "downloaded"),
		Uploaded:     num(f, "uploaded"),
		Ratio:        float(f, "ratio"),
		ETA:          num(f, "eta"),
		AddedOn:      num(f, "added_on"),
		CompletionOn: num(f, "completion_on"),
		SeedingTime:  num(f, "seeding_time"),
		Category:     str(f, "category"),
		SavePath:     str(f, "save_path"),
		TrackerURL:   str(f, "tracker"),
	}
	if t.Hash == "" {
		t.Hash = hash
	}
	if t.Size == 0 {
		t.Size = num(f, "total_size")
	}
	t.Tags = splitCommas(str(f, "tags"))
	return t
}

// FieldMap translates qBittorrent's field names to the API's, so an SSE
// delta can carry only the fields that actually moved.
var FieldMap = map[string]string{
	"name":          "name",
	"size":          "size",
	"total_size":    "size",
	"progress":      "progress",
	"state":         "state",
	"dlspeed":       "dl_speed",
	"upspeed":       "up_speed",
	"downloaded":    "downloaded",
	"uploaded":      "uploaded",
	"ratio":         "ratio",
	"eta":           "eta",
	"added_on":      "added_on",
	"completion_on": "completion_on",
	"seeding_time":  "seeding_time",
	"category":      "category",
	"tags":          "tags",
	"save_path":     "save_path",
}

// APIValue returns the API-shaped value of one field of a torrent.
func (t Torrent) APIValue(apiField string) (any, bool) {
	switch apiField {
	case "name":
		return t.Name, true
	case "size":
		return t.Size, true
	case "progress":
		return t.Progress, true
	case "state":
		return t.State, true
	case "dl_speed":
		return t.DlSpeed, true
	case "up_speed":
		return t.UpSpeed, true
	case "downloaded":
		return t.Downloaded, true
	case "uploaded":
		return t.Uploaded, true
	case "ratio":
		return t.Ratio, true
	case "eta":
		return t.ETA, true
	case "added_on":
		return t.AddedOn, true
	case "completion_on":
		return t.CompletionOn, true
	case "seeding_time":
		return t.SeedingTime, true
	case "category":
		return t.Category, true
	case "tags":
		return t.Tags, true
	case "save_path":
		return t.SavePath, true
	}
	return nil, false
}

func str(f map[string]any, key string) string {
	if v, ok := f[key].(string); ok {
		return v
	}
	return ""
}

func firstStr(f map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := str(f, k); v != "" {
			return v
		}
	}
	return ""
}

func num(f map[string]any, key string) int64 {
	if v, ok := f[key].(float64); ok {
		return int64(v)
	}
	return 0
}

func float(f map[string]any, key string) float64 {
	if v, ok := f[key].(float64); ok {
		return v
	}
	return 0
}

func splitCommas(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
