package torrentfile

import (
	"crypto/sha1"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

// bstr bencodes a byte string: "<length>:<bytes>".
func bstr(s string) string { return strconv.Itoa(len(s)) + ":" + s }

// buildTorrent assembles a minimal single-file torrent and returns both
// the bytes and the infohash computed independently, so the test does not
// simply agree with the code under test.
func buildTorrent(name string, extra string) (data []byte, wantHash string) {
	info := "d" +
		bstr("length") + "i1024e" +
		bstr("name") + bstr(name) +
		bstr("piece length") + "i16384e" +
		bstr("pieces") + bstr("aaaaaaaaaaaaaaaaaaaa") +
		"e"
	body := "d" + bstr("announce") + bstr("https://tracker.example/announce") +
		extra + bstr("info") + info + "e"
	sum := sha1.Sum([]byte(info))
	return []byte(body), hex.EncodeToString(sum[:])
}

func TestParseExtractsInfohashAndName(t *testing.T) {
	data, want := buildTorrent("Some.Release.2024", "")
	got, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.InfoHash != want {
		t.Fatalf("infohash = %s, want %s", got.InfoHash, want)
	}
	if got.Name != "Some.Release.2024" {
		t.Fatalf("name = %q", got.Name)
	}
}

// The hash must come from the raw bytes of the info dictionary. A parser
// that re-encoded a decoded value would silently normalise key order and
// produce a different, wrong hash.
func TestInfohashIgnoresSurroundingKeys(t *testing.T) {
	plain, want := buildTorrent("Release", "")
	decorated, _ := buildTorrent("Release", bstr("creation date")+"i1700000000e")

	a, err := Parse(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(decorated)
	if err != nil {
		t.Fatal(err)
	}
	if a.InfoHash != want || b.InfoHash != want {
		t.Fatalf("hashes differ with surrounding keys: %s vs %s", a.InfoHash, b.InfoHash)
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	cases := map[string][]byte{
		"empty":        {},
		"not bencode":  []byte("this is not a torrent"),
		"truncated":    []byte("d" + bstr("announce") + "30:https://tracker.example/an"),
		"no info dict": []byte("d" + bstr("announce") + bstr("hello") + "e"),
		"list at root": []byte("le"),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(data); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestParseHandlesNestedStructures(t *testing.T) {
	// announce-list is a list of lists; the reader must walk it without
	// mistaking its contents for the info dictionary.
	info := "d" + bstr("length") + "i1e" + bstr("name") + bstr("a") +
		bstr("piece length") + "i1e" + bstr("pieces") + bstr("aaaaaaaaaaaaaaaaaaaa") + "e"
	body := "d" + bstr("announce-list") + "ll" + bstr("https://tracker.example/announce") + "ee" +
		bstr("info") + info + "e"
	got, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "a" {
		t.Fatalf("name = %q, want a", got.Name)
	}
	if len(got.InfoHash) != 40 {
		t.Fatalf("infohash = %q", got.InfoHash)
	}
}

// buildMultiFile assembles a multi-file torrent. `files` is a list of
// (path components joined by "/", length) pairs.
func buildMultiFile(t *testing.T, name string, pieceLength int64, pieces string, files [][2]any) []byte {
	t.Helper()

	var list string
	for _, f := range files {
		path := f[0].(string)
		length := f[1].(int)
		var components string
		var n int
		for _, part := range strings.Split(path, "/") {
			components += bstr(part)
			n++
		}
		list += "d" + bstr("length") + "i" + strconv.Itoa(length) + "e" +
			bstr("path") + "l" + components + "e" + "e"
	}

	info := "d" +
		bstr("files") + "l" + list + "e" +
		bstr("name") + bstr(name) +
		bstr("piece length") + "i" + strconv.FormatInt(pieceLength, 10) + "e" +
		bstr("pieces") + bstr(pieces) +
		bstr("private") + "i1e" +
		"e"

	body := "d" +
		bstr("announce") + bstr("https://tracker.example/announce") +
		bstr("announce-list") + "ll" + bstr("https://tracker.example/announce") + "e" +
		"l" + bstr("https://backup.example/announce") + "ee" +
		bstr("info") + info +
		"e"
	return []byte(body)
}

func TestParseMetaReadsTheWholeTorrent(t *testing.T) {
	data := buildMultiFile(t, "Some.Release", 16384, "aaaaaaaaaaaaaaaaaaaa", [][2]any{
		{"Some.Release/video.mkv", 1024},
		{"Some.Release/subs/en.srt", 16},
	})

	meta, err := ParseMeta(data)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "Some.Release" {
		t.Fatalf("name = %q", meta.Name)
	}
	if len(meta.Files) != 2 {
		t.Fatalf("files = %+v, want 2", meta.Files)
	}
	if meta.Files[0].Name() != "Some.Release/video.mkv" || meta.Files[0].Length != 1024 {
		t.Fatalf("first file = %+v", meta.Files[0])
	}
	if meta.Files[1].Name() != "Some.Release/subs/en.srt" {
		t.Fatalf("nested path was flattened wrongly: %+v", meta.Files[1])
	}
	if meta.TotalLength != 1040 {
		t.Fatalf("total = %d, want 1040", meta.TotalLength)
	}
	if meta.PieceLength != 16384 {
		t.Fatalf("piece length = %d", meta.PieceLength)
	}
	if string(meta.Pieces) != "aaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("pieces = %q", meta.Pieces)
	}
	if !meta.Private {
		t.Fatal("private flag was not read")
	}
	if len(meta.Announce) != 2 {
		t.Fatalf("announce = %v, want the announce plus the backup tier", meta.Announce)
	}
}

// The identity Parse returns must not change just because more of the file
// is being read.
func TestParseMetaAgreesWithParse(t *testing.T) {
	cases := map[string][]byte{
		"single-file": firstReturn(buildTorrent("Some.Release.2024", "")),
		"multi-file": buildMultiFile(t, "Pack", 16384, "aaaaaaaaaaaaaaaaaaaa", [][2]any{
			{"Pack/a.mkv", 10}, {"Pack/b.mkv", 20},
		}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			info, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			meta, err := ParseMeta(data)
			if err != nil {
				t.Fatal(err)
			}
			if meta.InfoHash != info.InfoHash {
				t.Fatalf("infohash differs: %s vs %s", meta.InfoHash, info.InfoHash)
			}
			if meta.Name != info.Name {
				t.Fatalf("name %q vs %q", meta.Name, info.Name)
			}
			// The span must point at real bytes, for a future rewriter.
			if meta.InfoSpan[0] <= 0 || meta.InfoSpan[1] <= meta.InfoSpan[0] {
				t.Fatalf("info span = %v", meta.InfoSpan)
			}
		})
	}
}

// A single-file torrent has info.length and no info.files; it must still
// come back as a one-entry list so callers need only one shape.
func TestParseMetaNormalisesSingleFileTorrents(t *testing.T) {
	data, _ := buildTorrent("Some.Release.2024", "")

	meta, err := ParseMeta(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.Files) != 1 {
		t.Fatalf("files = %+v, want one entry", meta.Files)
	}
	if meta.Files[0].Name() != "Some.Release.2024" || meta.Files[0].Length != 1024 {
		t.Fatalf("file = %+v", meta.Files[0])
	}
	if meta.TotalLength != 1024 {
		t.Fatalf("total = %d", meta.TotalLength)
	}
}

func TestParseMetaRejectsGarbage(t *testing.T) {
	if _, err := ParseMeta([]byte("not a torrent")); err == nil {
		t.Fatal("expected an error")
	}
}

func firstReturn(data []byte, _ string) []byte { return data }
