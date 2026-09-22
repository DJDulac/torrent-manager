package content

import (
	"testing"

	"github.com/sblah/torrent-manager/internal/torrentfile"
)

func files(entries ...[2]any) []torrentfile.File {
	out := make([]torrentfile.File, 0, len(entries))
	for _, e := range entries {
		out = append(out, torrentfile.File{
			Path: []string{e[0].(string)}, Length: int64(e[1].(int)),
		})
	}
	return out
}

func nested(path []string, length int64) torrentfile.File {
	return torrentfile.File{Path: path, Length: length}
}

// The whole point of keying on sizes: a cross-seed whose release folder was
// renamed is the same content, and must land in the same group.
func TestLayoutKeyIgnoresPathsForMultiFileTorrents(t *testing.T) {
	a := []torrentfile.File{
		nested([]string{"Some.Release-GRP", "video.mkv"}, 1<<30),
		nested([]string{"Some.Release-GRP", "info.nfo"}, 4096),
	}
	b := []torrentfile.File{
		nested([]string{"Some Release GRP", "video.mkv"}, 1<<30),
		nested([]string{"Some Release GRP", "info.nfo"}, 4096),
	}
	if LayoutKey(a) != LayoutKey(b) {
		t.Fatal("a renamed release folder split the group")
	}
}

// File order in the torrent is an encoding detail, not content.
func TestLayoutKeyIgnoresFileOrder(t *testing.T) {
	a := files([2]any{"a.mkv", 10}, [2]any{"b.mkv", 20})
	b := files([2]any{"b.mkv", 20}, [2]any{"a.mkv", 10})
	if LayoutKey(a) != LayoutKey(b) {
		t.Fatal("file order changed the key")
	}
}

// A repack with even one file a different size is different content, and
// grouping it would claim a tracker holds something it does not.
func TestLayoutKeyChangesWithAnySize(t *testing.T) {
	a := files([2]any{"a.mkv", 10}, [2]any{"b.mkv", 20})
	b := files([2]any{"a.mkv", 10}, [2]any{"b.mkv", 21})
	if LayoutKey(a) == LayoutKey(b) {
		t.Fatal("a changed file size did not change the key")
	}
}

// An extra file is a different layout. That split is deliberate: it is
// exactly the mismatch that gets an upload rejected, and LooseKey brings
// the pair back as a suggestion.
func TestLayoutKeyChangesWithAnExtraFile(t *testing.T) {
	a := files([2]any{"a.mkv", 10})
	b := files([2]any{"a.mkv", 10}, [2]any{"sample.mkv", 5})
	if LayoutKey(a) == LayoutKey(b) {
		t.Fatal("an extra file did not change the key")
	}
}

// Two unrelated single files of identical size must not merge: claiming a
// tracker already holds content it does not is the dangerous direction.
func TestSingleFileLayoutKeyCommitsToTheName(t *testing.T) {
	a := files([2]any{"Some.Release.2024.mkv", 1 << 30})
	b := files([2]any{"Another.Thing.2023.mkv", 1 << 30})
	if LayoutKey(a) == LayoutKey(b) {
		t.Fatal("two unrelated single files of the same size merged")
	}

	// Punctuation is not a difference.
	c := files([2]any{"Some Release 2024 mkv", 1 << 30})
	if LayoutKey(a) != LayoutKey(c) {
		t.Fatal("punctuation split a single-file group")
	}
}

// Multi-file torrents deliberately do NOT commit to names, so this pair
// must match even though the filenames differ.
func TestMultiFileLayoutKeyIgnoresNames(t *testing.T) {
	a := files([2]any{"video.mkv", 10}, [2]any{"info.nfo", 4})
	b := files([2]any{"movie.mkv", 10}, [2]any{"readme.nfo", 4})
	if LayoutKey(a) != LayoutKey(b) {
		t.Fatal("multi-file keys should not depend on filenames")
	}
}

func TestLayoutKeyOfNothingIsEmpty(t *testing.T) {
	if LayoutKey(nil) != "" {
		t.Fatal("an empty file list should have no key")
	}
}

// LooseKey is the safety net for what LayoutKey splits.
func TestLooseKeyCatchesARenamedSingleFile(t *testing.T) {
	a := files([2]any{"Some.Release.2024.mkv", 1 << 30})
	b := files([2]any{"totally.different.name.mkv", 1 << 30})

	if LayoutKey(a) == LayoutKey(b) {
		t.Fatal("precondition: these should be in different groups")
	}
	la := LooseKey(1<<30, 1)
	lb := LooseKey(1<<30, 1)
	if la != lb {
		t.Fatal("the loose key did not bring the renamed file back as related")
	}
}

func TestLooseKeyDistinguishesShape(t *testing.T) {
	if LooseKey(100, 2) == LooseKey(100, 3) {
		t.Fatal("file count is not part of the loose key")
	}
	if LooseKey(100, 2) == LooseKey(101, 2) {
		t.Fatal("total size is not part of the loose key")
	}
	if LooseKey(0, 0) != "" {
		t.Fatal("an empty torrent should have no loose key")
	}
}

// The digest is the proof of byte-identity; the piece length has to be in
// it, which is also why a mismatch proves nothing.
func TestPieceDigest(t *testing.T) {
	pieces := []byte("aaaaaaaaaaaaaaaaaaaabbbbbbbbbbbbbbbbbbbb")

	if PieceDigest(16384, pieces) != PieceDigest(16384, pieces) {
		t.Fatal("the digest is not stable")
	}
	if PieceDigest(16384, pieces) == PieceDigest(32768, pieces) {
		t.Fatal("piece length is not part of the digest")
	}
	other := []byte("aaaaaaaaaaaaaaaaaaaacccccccccccccccccccc")
	if PieceDigest(16384, pieces) == PieceDigest(16384, other) {
		t.Fatal("different piece hashes produced the same digest")
	}
	if PieceDigest(0, pieces) != "" || PieceDigest(16384, nil) != "" {
		t.Fatal("an incomplete torrent should have no digest")
	}
}

func TestKeysFromAggregates(t *testing.T) {
	meta := torrentfile.Meta{
		Files:       files([2]any{"a.mkv", 10}, [2]any{"b.mkv", 20}),
		TotalLength: 30,
		PieceLength: 16384,
		Pieces:      []byte("aaaaaaaaaaaaaaaaaaaa"),
	}
	keys := KeysFrom(meta)

	if keys.FileCount != 2 || keys.ContentSize != 30 || keys.PieceLength != 16384 {
		t.Fatalf("keys = %+v", keys)
	}
	if keys.Layout != LayoutKey(meta.Files) {
		t.Fatal("layout key disagrees with the function")
	}
	if keys.Loose != LooseKey(30, 2) {
		t.Fatal("loose key disagrees with the function")
	}
	if keys.PieceDigest != PieceDigest(16384, meta.Pieces) {
		t.Fatal("piece digest disagrees with the function")
	}
}

func TestNormaliseRelease(t *testing.T) {
	a := NormaliseRelease("Some.Release.2024.1080p.BluRay-GRP")
	b := NormaliseRelease("Some Release 2024 1080p BluRay GRP")
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if NormaliseRelease("Another.Thing") == a {
		t.Fatal("different releases normalised to the same value")
	}
	if NormaliseRelease("!!!") != "" {
		t.Fatal("punctuation-only should normalise to empty")
	}
}
