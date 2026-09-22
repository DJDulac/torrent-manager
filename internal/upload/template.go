// Package upload prepares an upload to a tracker that is missing content
// you already hold.
//
// It prepares and never submits. There is no tracker login anywhere here
// and no per-site code: each tracker's rules are data an operator fills in
// once, so adding a tracker is a form rather than a release. What comes out
// is a title, a category, a BBCode description and a .torrent rewritten for
// the target — everything the tracker's own upload form wants.
//
// The tool cannot produce mediainfo or screenshots, because it never reads
// a file. Those are fields the operator pastes, and they are remembered
// against the content rather than the tracker so the second upload of the
// same release is quick.
package upload

import (
	"fmt"
	"sort"
	"strings"
	"text/template"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

// maxListedFiles caps the file list a template can render. A pack with ten
// thousand files would produce a description no tracker will accept and no
// human will read, so the tail becomes a count.
const maxListedFiles = 200

// File is one entry in a rendered description.
type File struct {
	Name string
	Size int64
}

// SizeHuman renders the size the way a description should show it.
func (f File) SizeHuman() string { return Bytes(f.Size) }

// Release is what a template renders against.
type Release struct {
	// Name is the release name as the torrent carries it.
	Name string
	// Title is what will go in the tracker's title field, already
	// rendered — templates can use it to keep the two consistent.
	Title string

	Size      int64
	FileCount int
	// Files is capped; MoreFiles is how many were left off.
	Files     []File
	MoreFiles int

	PieceLength int64
	Private     bool

	// Tracker is where this is going.
	Tracker model.TrackerRef
	// From names the trackers that already hold this content.
	From []string

	Category string

	// Pasted by the operator; empty unless they filled it in.
	MediaInfo   string
	NFO         string
	Screenshots string
	Notes       string
}

// SizeHuman renders the total size.
func (r Release) SizeHuman() string { return Bytes(r.Size) }

// DefaultTitle is used when a tracker has no title format of its own.
const DefaultTitle = `{{ .Name }}`

// DefaultDescription is used when a tracker has no template of its own, so
// a tracker works before anyone has written one. It only states what is
// actually known — no invented technical detail.
const DefaultDescription = `[b]{{ .Name }}[/b]

[b]Contents[/b]
{{ .FileCount }} file{{ if ne .FileCount 1 }}s{{ end }}, {{ .SizeHuman }}
[list]
{{- range .Files }}
[*]{{ .Name }} — {{ .SizeHuman }}
{{- end }}
{{- if .MoreFiles }}
[*]… and {{ .MoreFiles }} more
{{- end }}
[/list]
{{- if .MediaInfo }}

[b]MediaInfo[/b]
[code]{{ .MediaInfo }}[/code]
{{- end }}
{{- if .NFO }}

[b]NFO[/b]
[code]{{ .NFO }}[/code]
{{- end }}
{{- if .Screenshots }}

[b]Screenshots[/b]
{{ .Screenshots }}
{{- end }}
{{- if .Notes }}

{{ .Notes }}
{{- end }}
`

var funcs = template.FuncMap{
	"bytes": Bytes,
	"upper": strings.ToUpper,
	"lower": strings.ToLower,
	"join":  strings.Join,
	"trim":  strings.TrimSpace,
}

// Render renders one template against a release.
//
// Templates are operator-written and run on the operator's own server
// against their own data, so the risk here is a typo rather than an
// attacker; a parse error is reported as a validation failure so it shows
// up in the editor rather than at upload time.
func Render(name, text string, release Release) (string, error) {
	tmpl, err := template.New(name).Funcs(funcs).Parse(text)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, release); err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// Validate checks a template pair without rendering anything real, so the
// editor can refuse to save something that would fail later.
func Validate(t model.UploadTemplate) error {
	sample := Release{
		Name: "Some.Release.2024.2160p.REMUX-GRP", Title: "Some.Release.2024.2160p.REMUX-GRP",
		Size: 68719476736, FileCount: 2,
		Files:   []File{{Name: "video.mkv", Size: 68719476736}, {Name: "info.nfo", Size: 4096}},
		Tracker: model.TrackerRef{Slug: "example", Name: "Example"},
		From:    []string{"Another Tracker"},
	}
	if _, err := Render("title", orDefault(t.TitleFormat, DefaultTitle), sample); err != nil {
		return err
	}
	if _, err := Render("description", orDefault(t.Description, DefaultDescription), sample); err != nil {
		return err
	}
	return nil
}

func orDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// ReleaseFrom builds the template data from a parsed torrent.
func ReleaseFrom(meta torrentfile.Meta, tracker model.TrackerRef) Release {
	content := meta.ContentFiles()

	r := Release{
		Name:        meta.Name,
		FileCount:   len(content),
		PieceLength: meta.PieceLength,
		Private:     meta.Private,
		Tracker:     tracker,
	}
	for _, f := range content {
		r.Size += f.Length
	}

	// Largest first: the files a reader cares about come first, and the
	// tail that gets cut is the one nobody misses.
	sorted := make([]torrentfile.File, len(content))
	copy(sorted, content)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Length > sorted[j].Length })

	for i, f := range sorted {
		if i >= maxListedFiles {
			r.MoreFiles = len(sorted) - maxListedFiles
			break
		}
		r.Files = append(r.Files, File{Name: f.Name(), Size: f.Length})
	}
	return r
}

var units = []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}

// Bytes formats a size for a description.
func Bytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	value := float64(n)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d %s", n, units[i])
	}
	return fmt.Sprintf("%.2f %s", value, units[i])
}
