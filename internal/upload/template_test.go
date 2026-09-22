package upload

import (
	"strings"
	"testing"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/torrentfile"
)

func sampleRelease() Release {
	return Release{
		Name: "Some.Release.2024.2160p.REMUX-GRP", Title: "Some.Release.2024.2160p.REMUX-GRP",
		Size: 68719476736, FileCount: 2,
		Files: []File{
			{Name: "video.mkv", Size: 68719476736},
			{Name: "info.nfo", Size: 4096},
		},
		Tracker: model.TrackerRef{Slug: "example", Name: "Example HD"},
		From:    []string{"Another Tracker"},
	}
}

func TestDefaultDescriptionStatesOnlyWhatIsKnown(t *testing.T) {
	out, err := Render("description", DefaultDescription, sampleRelease())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Some.Release.2024.2160p.REMUX-GRP", "video.mkv", "64.00 GiB", "[list]", "[/list]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("description is missing %q:\n%s", want, out)
		}
	}
	// Nothing technical is invented: with no mediainfo pasted, no
	// mediainfo section appears.
	if strings.Contains(out, "MediaInfo") {
		t.Fatalf("a MediaInfo section appeared without any being supplied:\n%s", out)
	}
}

func TestDescriptionIncludesPastedFields(t *testing.T) {
	release := sampleRelease()
	release.MediaInfo = "Video: HEVC"
	release.NFO = "some nfo"
	release.Screenshots = "[img]https://example/1.png[/img]"
	release.Notes = "Sourced from a friend."

	out, err := Render("description", DefaultDescription, release)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MediaInfo", "Video: HEVC", "NFO", "Screenshots", "Sourced from a friend."} {
		if !strings.Contains(out, want) {
			t.Errorf("description is missing %q:\n%s", want, out)
		}
	}
}

// A pack with ten thousand files would produce a description no tracker
// accepts and nobody reads.
func TestFileListIsCapped(t *testing.T) {
	var files []torrentfile.File
	for i := range maxListedFiles + 50 {
		files = append(files, torrentfile.File{
			Path:   []string{"Pack", "file" + string(rune('a'+i%26)) + ".bin"},
			Length: int64(i + 1),
		})
	}
	release := ReleaseFrom(torrentfile.Meta{Files: files}, model.TrackerRef{})

	if len(release.Files) != maxListedFiles {
		t.Fatalf("listed %d files, want the cap of %d", len(release.Files), maxListedFiles)
	}
	if release.MoreFiles != 50 {
		t.Fatalf("MoreFiles = %d, want 50", release.MoreFiles)
	}
	if release.FileCount != maxListedFiles+50 {
		t.Fatalf("FileCount = %d, want the real total", release.FileCount)
	}

	out, err := Render("description", DefaultDescription, release)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "and 50 more") {
		t.Fatalf("the truncation was not disclosed:\n%s", out[:300])
	}
}

// The largest files are the ones a reader cares about, so the tail that
// gets cut is the one nobody misses.
func TestFilesAreListedLargestFirst(t *testing.T) {
	release := ReleaseFrom(torrentfile.Meta{Files: []torrentfile.File{
		{Path: []string{"small.nfo"}, Length: 10},
		{Path: []string{"big.mkv"}, Length: 1000},
		{Path: []string{"mid.srt"}, Length: 100},
	}}, model.TrackerRef{})

	if release.Files[0].Name != "big.mkv" || release.Files[2].Name != "small.nfo" {
		t.Fatalf("files are not ordered by size: %+v", release.Files)
	}
}

// Padding is an encoding choice of whoever made the torrent, so it must
// not show up in a description or count towards the size.
func TestReleaseExcludesPadding(t *testing.T) {
	release := ReleaseFrom(torrentfile.Meta{Files: []torrentfile.File{
		{Path: []string{"video.mkv"}, Length: 1000},
		{Path: []string{".pad", "512"}, Length: 512},
		{Path: []string{"empty.txt"}, Length: 0},
	}}, model.TrackerRef{})

	if release.FileCount != 1 {
		t.Fatalf("file count = %d, want 1", release.FileCount)
	}
	if release.Size != 1000 {
		t.Fatalf("size = %d, want 1000", release.Size)
	}
}

func TestCustomTemplatesRender(t *testing.T) {
	out, err := Render("title", `{{ upper .Name }} [{{ .Tracker.Name }}]`, sampleRelease())
	if err != nil {
		t.Fatal(err)
	}
	if out != "SOME.RELEASE.2024.2160P.REMUX-GRP [Example HD]" {
		t.Fatalf("rendered %q", out)
	}

	out, err = Render("description", `{{ bytes .Size }} from {{ join .From ", " }}`, sampleRelease())
	if err != nil {
		t.Fatal(err)
	}
	if out != "64.00 GiB from Another Tracker" {
		t.Fatalf("rendered %q", out)
	}
}

// A typo must be caught in the editor, not at upload time.
func TestValidateRejectsABrokenTemplate(t *testing.T) {
	err := Validate(model.UploadTemplate{Description: "{{ .Name "})
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if err := Validate(model.UploadTemplate{Description: "{{ .Nope.Deeper }}"}); err == nil {
		t.Fatal("expected an execution error for an unknown field")
	}
	if err := Validate(model.UploadTemplate{}); err != nil {
		t.Fatalf("the built-in defaults must validate: %v", err)
	}
}

func TestFilenameIsSafeAndScopedByTracker(t *testing.T) {
	got := Filename("Some/Release: 2024 \"REMUX\"", "example-hd")
	if strings.ContainsAny(got, "/: \"") {
		t.Fatalf("unsafe characters survived: %q", got)
	}
	if !strings.HasSuffix(got, ".example-hd.torrent") {
		t.Fatalf("filename is not scoped by tracker: %q", got)
	}
	// Two trackers must not collide.
	if Filename("Release", "a") == Filename("Release", "b") {
		t.Fatal("two trackers produced the same filename")
	}
	if !strings.HasPrefix(Filename("", "x"), "release.") {
		t.Fatalf("an empty name produced %q", Filename("", "x"))
	}
}

func TestBytes(t *testing.T) {
	cases := map[int64]string{
		0: "0 B", 512: "512 B", 1024: "1.00 KiB", 1 << 30: "1.00 GiB",
	}
	for in, want := range cases {
		if got := Bytes(in); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", in, got, want)
		}
	}
}
