// Package content decides when two torrents carry the same content, and
// runs the scan that works it out.
//
// Three keys do the work, and they are deliberately different strengths:
//
//   - LayoutKey groups. Two torrents with the same layout key hold the same
//     files at the same sizes, whatever the folder above them is called.
//   - PieceDigest verifies. Two torrents with the same digest cover
//     byte-identical data, proven from the .torrent alone — no file is ever
//     read. A digest that differs proves nothing, because a different piece
//     length hashes identical bytes differently.
//   - LooseKey only suggests. It catches the near misses — one extra file,
//     a renamed single file — that a strict layout key splits apart, so the
//     operator can see the difference rather than being told there is none.
//
// Everything here is a pure function over a parsed .torrent.
package content

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/sblah/torrent-manager/internal/torrentfile"
)

// Key algorithm versions. They prefix every digest so that changing an
// algorithm cannot silently merge old keys with new ones: the keys simply
// stop matching, and a rescan recomputes them.
const (
	layoutVersion = "layout1"
	looseVersion  = "loose1"
	pieceVersion  = "piece1"
)

// Keys is everything the scan derives from one .torrent.
type Keys struct {
	Layout      string
	Loose       string
	PieceDigest string
	PieceLength int64
	FileCount   int
	ContentSize int64
}

// KeysFrom derives every key from a parsed torrent.
//
// It keys over ContentFiles, not Files: padding and zero-length entries are
// an encoding choice of whoever made the torrent, and including them splits
// a padded release from an unpadded one that holds identical content.
func KeysFrom(meta torrentfile.Meta) Keys {
	files := meta.ContentFiles()

	var size int64
	for _, f := range files {
		size += f.Length
	}
	return Keys{
		Layout:      LayoutKey(files),
		Loose:       LooseKey(size, len(files)),
		PieceDigest: PieceDigest(meta.PieceLength, meta.Pieces),
		PieceLength: meta.PieceLength,
		FileCount:   len(files),
		ContentSize: size,
	}
}

// LayoutKey identifies a torrent's content by its file sizes.
//
// Sizes are sorted, so the order files appear in does not matter, and the
// paths are ignored, so a cross-seed whose top-level folder was renamed —
// the normal case — still matches.
//
// A single-file torrent additionally commits to its normalised filename.
// Without it two unrelated files of exactly the same size would share a
// key, and a false merge is the dangerous direction: it would claim a
// tracker already holds content it does not. The cost is that the same file
// published under two different names splits into two groups; LooseKey is
// what brings those back together as a suggestion.
func LayoutKey(files []torrentfile.File) string {
	if len(files) == 0 {
		return ""
	}
	sizes := make([]int64, len(files))
	for i, f := range files {
		sizes[i] = f.Length
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })

	h := sha256.New()
	fmt.Fprintf(h, "%s\n%d\n", layoutVersion, len(files))
	for _, size := range sizes {
		fmt.Fprintf(h, "%d\n", size)
	}
	if len(files) == 1 {
		path := files[0].Path
		fmt.Fprintf(h, "%s\n", NormaliseRelease(path[len(path)-1]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// LooseKey identifies a torrent by its shape alone: how many files, and how
// much data in total.
//
// It never groups anything. It exists so the group detail can say "these
// three are related but not identical" — the repack with one file resized,
// the release with an extra sample folder, the single file republished
// under another name. Those are exactly the differences that get an upload
// rejected, so they are worth showing rather than hiding.
func LooseKey(totalLength int64, fileCount int) string {
	if fileCount == 0 {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%d\n%d\n", looseVersion, fileCount, totalLength)
	return hex.EncodeToString(h.Sum(nil))
}

// PieceDigest reduces a torrent's piece hashes to one comparable value.
//
// The piece hashes are the content's own checksum, already computed by
// whoever made the torrent, and qBittorrent will hand them over in the
// exported .torrent. Two torrents with the same digest cover byte-identical
// data — proven, with no file ever read.
//
// The piece length is part of the digest because it has to be: the same
// bytes cut into different pieces hash differently. That is also why a
// mismatch is not evidence of anything, and why callers must present the
// result as "verified identical" or "unverified", never as "different".
func PieceDigest(pieceLength int64, pieces []byte) string {
	if pieceLength <= 0 || len(pieces) == 0 {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%d\n", pieceVersion, pieceLength)
	h.Write(pieces)
	return hex.EncodeToString(h.Sum(nil))
}

// NormaliseRelease reduces a release name to a comparable form: lowercase,
// with every run of punctuation collapsed to a single space, so
// "Some.Release-GRP" and "Some Release GRP" match.
//
// It lives here rather than beside the search annotator because two
// normalisers that disagreed would put the same release in one group and a
// different search result — a drift that would be very hard to notice.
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
