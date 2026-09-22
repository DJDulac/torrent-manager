// Package torrentfile reads a .torrent.
//
// Parse reads just enough to identify one — the v1 infohash and the display
// name — which is what lets an add report "already on seedbox-nl" as a
// duplicate rather than an error. ParseMeta reads the rest: the file list,
// the piece hashes and the announce URLs, which is what content identity
// needs.
//
// It remains a decoder only. Nothing here re-encodes bencode, because the
// infohash is the SHA-1 of the info dictionary's *raw* bytes and
// re-encoding would silently normalise key order and change it.
package torrentfile

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Info is what one .torrent tells us.
type Info struct {
	InfoHash string // v1, lowercase hex
	Name     string
}

// ErrNotTorrent means the bytes are not a bencoded torrent.
var ErrNotTorrent = errors.New("not a valid .torrent file")

// File is one entry of a torrent's file list. Path is the component list
// as the torrent stores it, so a caller can join it with whatever
// separator it needs without guessing where the boundaries were.
type File struct {
	Path   []string `json:"path"`
	Length int64    `json:"length"`
	// Attr is the optional info.files[].attr string. An "p" in it marks a
	// padding file, which is layout, not content.
	Attr string `json:"attr,omitempty"`
}

// IsPadding reports whether this entry is alignment padding rather than
// content.
//
// libtorrent-made torrents optionally insert pad files so each real file
// starts on a piece boundary. The same release published without padding
// has a different file list for identical content, so anything comparing
// content has to ignore these — otherwise it splits apart exactly the
// cross-seeds it is looking for. Zero-length files are excluded for the
// same reason: some creators omit them entirely.
func (f File) IsPadding() bool {
	if f.Length == 0 {
		return true
	}
	if strings.ContainsRune(f.Attr, 'p') {
		return true
	}
	for _, component := range f.Path {
		if component == ".pad" || strings.HasPrefix(component, "_____padding_file") {
			return true
		}
	}
	return false
}

// Name returns the file's path joined with forward slashes.
func (f File) Name() string { return strings.Join(f.Path, "/") }

// Meta is everything this package will read from a .torrent. It is
// separate from Info because the cheap identity path — "which torrent is
// this?" — runs on every add and should not pay for the rest.
type Meta struct {
	Info

	Files       []File
	TotalLength int64
	PieceLength int64
	// Pieces is the raw concatenated SHA-1 digests, 20 bytes per piece.
	// It is the content's own checksum: two torrents with the same piece
	// length and the same Pieces cover byte-identical data.
	Pieces   []byte
	Private  bool
	Announce []string

	// InfoSpan is the byte range of the info dictionary within the file
	// that was parsed. Anything rewriting a .torrent must copy these bytes
	// verbatim to keep the infohash, or re-encode them deliberately when
	// changing the infohash is the point.
	InfoSpan [2]int
}

// decode runs the parser once and returns the root dictionary, the info
// dictionary and the info dictionary's byte span.
func decode(data []byte) (root, info map[string]any, span [2]int, err error) {
	d := &decoder{buf: data}
	value, err := d.value()
	if err != nil {
		return nil, nil, span, fmt.Errorf("%w: %v", ErrNotTorrent, err)
	}
	root, ok := value.(map[string]any)
	if !ok {
		return nil, nil, span, fmt.Errorf("%w: top level is not a dictionary", ErrNotTorrent)
	}
	span, ok = d.spans["info"]
	if !ok {
		return nil, nil, span, fmt.Errorf("%w: no info dictionary", ErrNotTorrent)
	}
	info, _ = root["info"].(map[string]any)
	return root, info, span, nil
}

// Parse extracts the infohash and name.
//
// The infohash is the SHA-1 of the raw, unmodified bytes of the "info"
// dictionary, so the parser records where that dictionary starts and ends
// rather than re-encoding a decoded value: re-encoding would silently
// normalise key order and change the hash.
func Parse(data []byte) (Info, error) {
	var out Info

	_, info, span, err := decode(data)
	if err != nil {
		return out, err
	}
	sum := sha1.Sum(data[span[0]:span[1]])
	out.InfoHash = hex.EncodeToString(sum[:])

	if name, ok := info["name"].(string); ok {
		out.Name = name
	}
	return out, nil
}

// ParseMeta extracts everything: the identity Parse returns, plus the file
// list, the piece hashes and the announce URLs.
//
// It decodes the same tree Parse does — the extra cost is reading fields
// that were already in memory, not a second pass.
func ParseMeta(data []byte) (Meta, error) {
	var out Meta

	root, info, span, err := decode(data)
	if err != nil {
		return out, err
	}
	sum := sha1.Sum(data[span[0]:span[1]])
	out.InfoHash = hex.EncodeToString(sum[:])
	out.InfoSpan = span

	if name, ok := info["name"].(string); ok {
		out.Name = name
	}
	if n, ok := info["piece length"].(int64); ok {
		out.PieceLength = n
	}
	// Bencode strings are byte strings; the decoder keeps them as Go
	// strings holding raw bytes, so this conversion is lossless.
	if pieces, ok := info["pieces"].(string); ok {
		out.Pieces = []byte(pieces)
	}
	if private, ok := info["private"].(int64); ok {
		out.Private = private == 1
	}

	out.Files = fileList(info, out.Name)
	for _, f := range out.Files {
		out.TotalLength += f.Length
	}
	out.Announce = announceList(root)
	return out, nil
}

// fileList normalises both torrent shapes into one. A single-file torrent
// has info.length and no info.files; its path is its name.
func fileList(info map[string]any, name string) []File {
	raw, ok := info["files"].([]any)
	if !ok {
		length, _ := info["length"].(int64)
		if length == 0 && name == "" {
			return nil
		}
		return []File{{Path: []string{name}, Length: length}}
	}

	out := make([]File, 0, len(raw))
	for _, entry := range raw {
		dict, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		length, _ := dict["length"].(int64)
		attr, _ := dict["attr"].(string)
		components, _ := dict["path"].([]any)

		path := make([]string, 0, len(components))
		for _, c := range components {
			if s, ok := c.(string); ok {
				path = append(path, s)
			}
		}
		if len(path) == 0 {
			continue
		}
		out = append(out, File{Path: path, Length: length, Attr: attr})
	}
	return out
}

// ContentFiles returns the files that carry content: padding and
// zero-length entries removed. This is what identity must be computed
// over; Files is the full list, for display.
func (m Meta) ContentFiles() []File {
	out := make([]File, 0, len(m.Files))
	for _, f := range m.Files {
		if f.IsPadding() {
			continue
		}
		out = append(out, f)
	}
	return out
}

// announceList collects every announce URL, preferring announce-list
// (which is tiered) and falling back to the single announce key.
func announceList(root map[string]any) []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(u string) {
		if u == "" {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}

	if announce, ok := root["announce"].(string); ok {
		add(announce)
	}
	tiers, _ := root["announce-list"].([]any)
	for _, tier := range tiers {
		entries, ok := tier.([]any)
		if !ok {
			continue
		}
		for _, entry := range entries {
			if u, ok := entry.(string); ok {
				add(u)
			}
		}
	}
	return out
}

// decoder is a single-pass bencode reader. It records the byte span of the
// top-level "info" value, which is the only reason it exists.
type decoder struct {
	buf   []byte
	pos   int
	depth int
	spans map[string][2]int
}

func (d *decoder) value() (any, error) {
	if d.pos >= len(d.buf) {
		return nil, errors.New("unexpected end of input")
	}
	switch c := d.buf[d.pos]; {
	case c == 'd':
		return d.dictionary()
	case c == 'l':
		return d.list()
	case c == 'i':
		return d.integer()
	case c >= '0' && c <= '9':
		return d.byteString()
	default:
		return nil, fmt.Errorf("unexpected byte %q at offset %d", c, d.pos)
	}
}

func (d *decoder) dictionary() (map[string]any, error) {
	d.pos++ // 'd'
	d.depth++
	defer func() { d.depth-- }()

	out := map[string]any{}
	for {
		if d.pos >= len(d.buf) {
			return nil, errors.New("unterminated dictionary")
		}
		if d.buf[d.pos] == 'e' {
			d.pos++
			return out, nil
		}
		key, err := d.byteString()
		if err != nil {
			return nil, err
		}
		start := d.pos
		val, err := d.value()
		if err != nil {
			return nil, err
		}
		// Only the top-level info dictionary matters, and recording it at
		// depth 1 avoids matching a nested "info" key deeper in the file.
		if d.depth == 1 && key == "info" {
			if d.spans == nil {
				d.spans = map[string][2]int{}
			}
			d.spans["info"] = [2]int{start, d.pos}
		}
		out[key] = val
	}
}

func (d *decoder) list() ([]any, error) {
	d.pos++ // 'l'
	var out []any
	for {
		if d.pos >= len(d.buf) {
			return nil, errors.New("unterminated list")
		}
		if d.buf[d.pos] == 'e' {
			d.pos++
			return out, nil
		}
		val, err := d.value()
		if err != nil {
			return nil, err
		}
		out = append(out, val)
	}
}

func (d *decoder) integer() (int64, error) {
	d.pos++ // 'i'
	end := d.indexFrom('e')
	if end < 0 {
		return 0, errors.New("unterminated integer")
	}
	n, err := strconv.ParseInt(string(d.buf[d.pos:end]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad integer at offset %d: %w", d.pos, err)
	}
	d.pos = end + 1
	return n, nil
}

func (d *decoder) byteString() (string, error) {
	colon := d.indexFrom(':')
	if colon < 0 {
		return "", errors.New("unterminated string length")
	}
	n, err := strconv.Atoi(string(d.buf[d.pos:colon]))
	if err != nil || n < 0 {
		return "", fmt.Errorf("bad string length at offset %d", d.pos)
	}
	start := colon + 1
	if start+n > len(d.buf) {
		return "", errors.New("string runs past end of input")
	}
	d.pos = start + n
	return string(d.buf[start : start+n]), nil
}

func (d *decoder) indexFrom(c byte) int {
	for i := d.pos; i < len(d.buf); i++ {
		if d.buf[i] == c {
			return i
		}
	}
	return -1
}
