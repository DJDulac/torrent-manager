package indexer

import (
	"testing"

	"github.com/sblah/torrent-manager/internal/prowlarr"
)

func TestSlugPrefersTheDefinitionName(t *testing.T) {
	// The definition name survives a tracker rebranding, which is what
	// keeps a policy attached to it.
	idx := prowlarr.Indexer{Name: "Example HD (renamed)", DefinitionName: "ExampleHD"}
	if got := Slug(idx); got != "examplehd" {
		t.Fatalf("Slug = %q", got)
	}
	idx = prowlarr.Indexer{Name: "Example HD"}
	if got := Slug(idx); got != "example-hd" {
		t.Fatalf("Slug without a definition name = %q", got)
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Example HD":      "example-hd",
		"  Spaced  Out  ": "spaced-out",
		"Tracker.org":     "tracker-org",
		"A/B & C":         "a-b-c",
		"!!!":             "",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

// Cross-seed candidate detection compares normalised names, so the same
// content released with different punctuation still matches.
func TestNormaliseRelease(t *testing.T) {
	a := NormaliseRelease("Some.Release.2024.1080p.BluRay-GRP")
	b := NormaliseRelease("Some Release 2024 1080p BluRay GRP")
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if NormaliseRelease("Another.Thing") == a {
		t.Fatal("different releases normalised to the same value")
	}
}

func TestIndexerHostsCollectsEveryKnownHost(t *testing.T) {
	idx := prowlarr.Indexer{
		IndexerUrls: []string{"https://example.org/", "https://mirror.example.org/"},
		Fields: []struct {
			Name  string `json:"name"`
			Value any    `json:"value"`
		}{{Name: "baseUrl", Value: "https://example.org/"}},
	}
	hosts := indexerHosts(idx)
	if len(hosts) != 2 {
		t.Fatalf("hosts = %v, want two distinct hosts", hosts)
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		if seen[h] {
			t.Fatalf("duplicate host %q", h)
		}
		seen[h] = true
	}
	if !seen["example.org"] || !seen["mirror.example.org"] {
		t.Fatalf("hosts = %v", hosts)
	}
}

func TestNewznabNormalisation(t *testing.T) {
	cases := []struct {
		id, parent, want int64
	}{
		{2040, 0, 2000},      // Movies/HD
		{5030, 0, 5000},      // TV/SD
		{100042, 2000, 2000}, // tracker-native id, normalised via its parent
		{42, 0, 0},
	}
	for _, tc := range cases {
		if got := prowlarr.NewznabID(tc.id, tc.parent); got != tc.want {
			t.Errorf("NewznabID(%d, %d) = %d, want %d", tc.id, tc.parent, got, tc.want)
		}
	}
}

func TestFlattenCategoriesKeepsParents(t *testing.T) {
	cats := []prowlarr.Category{{
		ID: 2000, Name: "Movies",
		SubCategories: []prowlarr.Category{
			{ID: 2040, Name: "Movies/HD"},
			{ID: 2045, Name: "Movies/Remux"},
		},
	}}
	var flat []prowlarr.FlatCategory
	prowlarr.FlattenCategories(cats, 0, &flat)

	if len(flat) != 3 {
		t.Fatalf("flattened to %d entries, want 3", len(flat))
	}
	for _, c := range flat {
		if c.ID != 2000 && c.Parent != 2000 {
			t.Fatalf("subcategory %d lost its parent", c.ID)
		}
	}
}
