package torrentfile

import (
	"crypto/sha1"
	"encoding/hex"
	"strconv"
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
