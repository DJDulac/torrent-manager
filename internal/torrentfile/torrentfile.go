// Package torrentfile reads just enough of a .torrent to identify it: the
// v1 infohash and the display name.
//
// Knowing the infohash before uploading is what lets an add report "already
// on seedbox-nl" as a duplicate rather than an error, and lets the UI offer
// cross-seeding instead. It is a deliberately minimal bencode reader: this
// package never needs the file list, the piece hashes, or to re-encode
// anything.
package torrentfile

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// Info is what one .torrent tells us.
type Info struct {
	InfoHash string // v1, lowercase hex
	Name     string
}

// ErrNotTorrent means the bytes are not a bencoded torrent.
var ErrNotTorrent = errors.New("not a valid .torrent file")

// Parse extracts the infohash and name.
//
// The infohash is the SHA-1 of the raw, unmodified bytes of the "info"
// dictionary, so the parser records where that dictionary starts and ends
// rather than re-encoding a decoded value: re-encoding would silently
// normalise key order and change the hash.
func Parse(data []byte) (Info, error) {
	var info Info

	d := &decoder{buf: data}
	root, err := d.value()
	if err != nil {
		return info, fmt.Errorf("%w: %v", ErrNotTorrent, err)
	}
	dict, ok := root.(map[string]any)
	if !ok {
		return info, fmt.Errorf("%w: top level is not a dictionary", ErrNotTorrent)
	}
	span, ok := d.spans["info"]
	if !ok {
		return info, fmt.Errorf("%w: no info dictionary", ErrNotTorrent)
	}

	sum := sha1.Sum(data[span[0]:span[1]])
	info.InfoHash = hex.EncodeToString(sum[:])

	if infoDict, ok := dict["info"].(map[string]any); ok {
		if name, ok := infoDict["name"].(string); ok {
			info.Name = name
		}
	}
	return info, nil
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
