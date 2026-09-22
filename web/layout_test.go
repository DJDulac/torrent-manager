package web

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The torrent table's header and body are separate DOM rows that must
// share one column geometry. They did not once, and the symptom — a header
// offset from its content by exactly a scrollbar's width — is easy to
// introduce and easy to miss. These tests assert the three places that
// describe the columns still agree.

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := files.ReadFile(name)
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	return string(b)
}

var cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)

// trackPattern matches one grid track: a minmax(), a length, or a fraction.
var trackPattern = regexp.MustCompile(`minmax\([^)]*\)|[\d.]+px|[\d.]+fr|auto`)

// tableTracks returns the track list declared in --table-cols.
func tableTracks(t *testing.T) []string {
	t.Helper()
	css := cssComment.ReplaceAllString(read(t, "css/tokens.css"), "")

	_, rest, ok := strings.Cut(css, "--table-cols:")
	if !ok {
		t.Fatal("tokens.css declares no --table-cols")
	}
	value, _, ok := strings.Cut(rest, ";")
	if !ok {
		t.Fatal("--table-cols is not terminated")
	}
	tracks := trackPattern.FindAllString(value, -1)
	if len(tracks) == 0 {
		t.Fatalf("no tracks parsed from %q", value)
	}
	return tracks
}

func TestColumnCountsAgree(t *testing.T) {
	tracks := tableTracks(t)

	// The header cells.
	headers := strings.Count(read(t, "index.html"), `role="columnheader"`)

	// The cell classes the renderer builds, counted between the COLUMNS
	// array's brackets.
	js := read(t, "js/table.js")
	_, rest, ok := strings.Cut(js, "const COLUMNS = [")
	if !ok {
		t.Fatal("table.js declares no COLUMNS array")
	}
	body, _, ok := strings.Cut(rest, "];")
	if !ok {
		t.Fatal("the COLUMNS array is not terminated")
	}
	cells := strings.Count(body, "cls:")

	if len(tracks) != headers || headers != cells {
		t.Fatalf("column counts disagree: %d grid tracks, %d header cells, %d rendered cells",
			len(tracks), headers, cells)
	}
}

// --table-min must equal the sum of the tracks' minimum widths. If it is
// smaller, the grid overflows its own container instead of scrolling;
// if larger, the table scrolls horizontally sooner than it needs to.
func TestTableMinimumMatchesTheTracks(t *testing.T) {
	tracks := tableTracks(t)

	sum := 0.0
	for _, track := range tracks {
		sum += minimumWidth(t, track)
	}

	css := cssComment.ReplaceAllString(read(t, "css/tokens.css"), "")
	_, rest, ok := strings.Cut(css, "--table-min:")
	if !ok {
		t.Fatal("tokens.css declares no --table-min")
	}
	value, _, _ := strings.Cut(rest, ";")
	declared, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(value), "px"), 64)
	if err != nil {
		t.Fatalf("parsing --table-min %q: %v", value, err)
	}

	if declared != sum {
		t.Fatalf("--table-min is %.0fpx but the tracks add up to %.0fpx", declared, sum)
	}
}

// minimumWidth returns a track's smallest width in pixels: the first
// argument of a minmax(), or the length itself. A bare fraction has no
// minimum and contributes nothing.
func minimumWidth(t *testing.T, track string) float64 {
	t.Helper()
	if strings.HasPrefix(track, "minmax(") {
		inner := strings.TrimSuffix(strings.TrimPrefix(track, "minmax("), ")")
		first, _, _ := strings.Cut(inner, ",")
		track = strings.TrimSpace(first)
	}
	switch {
	case strings.HasSuffix(track, "px"):
		v, err := strconv.ParseFloat(strings.TrimSuffix(track, "px"), 64)
		if err != nil {
			t.Fatalf("parsing track %q: %v", track, err)
		}
		return v
	case strings.HasSuffix(track, "fr"), track == "auto":
		return 0
	default:
		t.Fatalf("unrecognised track %q", track)
		return 0
	}
}

// The header and the body rows must both be driven by --table-cols. A
// second, hand-maintained width list is how they drifted apart before.
func TestHeaderAndBodyShareOneTrackList(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/table.css"), "")

	if n := strings.Count(css, "grid-template-columns: var(--table-cols)"); n != 1 {
		t.Fatalf("expected one shared grid-template-columns rule, found %d", n)
	}
	rule, _, _ := strings.Cut(css, "grid-template-columns: var(--table-cols)")
	for _, want := range []string{"thead tr", "tbody tr"} {
		if !strings.Contains(rule, want) {
			t.Fatalf("the shared column rule does not apply to %q", want)
		}
	}
	// Per-column widths must not reappear alongside the track list.
	for _, banned := range []string{"flex: 0 0", "flex: 1 1", "table-layout:"} {
		if strings.Contains(css, banned) {
			t.Fatalf("table.css reintroduces per-column sizing (%q)", banned)
		}
	}
}

// Rows are absolutely positioned, so their containing block must be the
// tbody. `position` on a table-row-group is undefined and ignored, which
// is what made rows size against the scroll container — and its scrollbar
// — instead of the table.
func TestRowsHaveARealContainingBlock(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/table.css"), "")

	tbody, _, ok := strings.Cut(css, "/* The single source")
	if !ok {
		tbody = css
	}
	_, decl, ok := strings.Cut(tbody, "table.torrents tbody {")
	if !ok {
		t.Fatal("no tbody rule found")
	}
	block, _, _ := strings.Cut(decl, "}")
	if !strings.Contains(block, "display: block") {
		t.Fatalf("the tbody must be a block to be a containing block, got %q", block)
	}
	if !strings.Contains(block, "position: relative") {
		t.Fatalf("the tbody must be positioned, got %q", block)
	}
}

// Overriding display on table elements removes their semantics from the
// accessibility tree, so the roles have to be explicit.
func TestTableSemanticsAreDeclared(t *testing.T) {
	html := read(t, "index.html")
	for _, want := range []string{
		`role="table"`, `role="rowgroup"`, `role="row"`, `role="columnheader"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html is missing %s", want)
		}
	}
	if !strings.Contains(read(t, "js/table.js"), `role: 'cell'`) {
		t.Error("rendered cells carry no role")
	}
}

// The centred content column is one token, used by the bars, the padded
// views and the table alike. A hard-coded width somewhere else is how
// they stop lining up.
func TestContentColumnIsTokenised(t *testing.T) {
	tokens := cssComment.ReplaceAllString(read(t, "css/tokens.css"), "")
	if !strings.Contains(tokens, "--content-max:") || !strings.Contains(tokens, "--content-gutter:") {
		t.Fatal("tokens.css must declare --content-max and --content-gutter")
	}

	layout := cssComment.ReplaceAllString(read(t, "css/layout.css"), "")
	if !strings.Contains(layout, "var(--content-gutter)") {
		t.Fatal("layout.css does not use the content gutter")
	}
	// The old hard-coded cap must be gone.
	if strings.Contains(layout, "1100px") {
		t.Fatal("layout.css still hard-codes a content width")
	}
}

// The spacer row is what gives the tbody its scroll height, since every
// real row is out of flow. Its rule has to out-specify the generic
// `tbody tr` rule, or the spacer is absolutely positioned too and the
// table stops scrolling.
func TestSpacerRuleOutSpecifiesTheGenericRow(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/table.css"), "")

	generic := "table.torrents tbody tr {"
	spacer := "table.torrents tbody tr.spacer-row {"

	if !strings.Contains(css, spacer) {
		t.Fatalf("the spacer rule must be written as %q so it wins over %q", spacer, generic)
	}
	if strings.Index(css, spacer) < strings.Index(css, generic) {
		t.Fatal("the spacer rule must come after the generic row rule")
	}

	_, decl, _ := strings.Cut(css, spacer)
	block, _, _ := strings.Cut(decl, "}")
	if !strings.Contains(block, "position: relative") {
		t.Fatalf("the spacer must stay in flow, got %q", block)
	}
}

// A view is described in three places — the nav link, the section, and
// the router's table — and adding one is exactly the change that silently
// half-lands.
func TestViewsAgree(t *testing.T) {
	html := read(t, "index.html")

	navPattern := regexp.MustCompile(`data-view="([a-z-]+)"`)
	nav := map[string]bool{}
	for _, m := range navPattern.FindAllStringSubmatch(html, -1) {
		nav[m[1]] = true
	}

	sectionPattern := regexp.MustCompile(`id="view-([a-z-]+)"`)
	sections := map[string]bool{}
	for _, m := range sectionPattern.FindAllStringSubmatch(html, -1) {
		sections[m[1]] = true
	}

	_, rest, ok := strings.Cut(read(t, "js/router.js"), "const ROUTES = [")
	if !ok {
		t.Fatal("router.js declares no ROUTES array")
	}
	list, _, _ := strings.Cut(rest, "]")
	router := map[string]bool{}
	for _, m := range regexp.MustCompile(`'([a-z-]+)'`).FindAllStringSubmatch(list, -1) {
		router[m[1]] = true
	}

	if len(nav) == 0 || len(sections) == 0 || len(router) == 0 {
		t.Fatalf("parsed nothing: nav=%v sections=%v router=%v", nav, sections, router)
	}
	for view := range nav {
		if !sections[view] {
			t.Errorf("nav button %q has no view section", view)
		}
		if !router[view] {
			t.Errorf("nav button %q is not in the router's views array", view)
		}
	}
	for view := range sections {
		if !nav[view] {
			t.Errorf("view section %q has no nav button", view)
		}
	}
	for view := range router {
		if !sections[view] {
			t.Errorf("router view %q has no section", view)
		}
	}
}

// Exactly one view may be visible on load, and it must be the one the
// router defaults to.
func TestExactlyOneViewStartsVisible(t *testing.T) {
	html := read(t, "index.html")

	visible := []string{}
	for _, m := range regexp.MustCompile(`(?s)<section class="view[^"]*" id="view-([a-z-]+)"([^>]*)>`).
		FindAllStringSubmatch(html, -1) {
		if !strings.Contains(m[2], "hidden") {
			visible = append(visible, m[1])
		}
	}
	if len(visible) != 1 {
		t.Fatalf("views visible on load: %v — want exactly one", visible)
	}
	if !strings.Contains(read(t, "js/router.js"), `const DEFAULT_ROUTE = 'overview'`) {
		t.Fatal("the router's default route is not overview")
	}
	if visible[0] != "overview" {
		t.Fatalf("%q starts visible but the router defaults to overview", visible[0])
	}
}

// Each page has its own URL, so the nav must be real links: middle-click,
// ctrl-click and "copy link address" are not worth losing to a click
// handler.
func TestNavEntriesAreLinks(t *testing.T) {
	html := read(t, "index.html")

	_, nav, ok := strings.Cut(html, "<nav aria-label=\"Views\">")
	if !ok {
		t.Fatal("no nav found")
	}
	block, _, _ := strings.Cut(nav, "</nav>")

	if strings.Contains(block, "<button") {
		t.Error("the nav still uses buttons; pages have URLs now")
	}
	links := strings.Count(block, "<a ")
	routed := strings.Count(block, "data-route")
	if links == 0 || links != routed {
		t.Errorf("%d nav links but %d carry data-route", links, routed)
	}
}

// Filter edits must not land in history, or Back steps backwards through
// someone's typing instead of returning them to the previous page.
func TestFilterChangesReplaceRatherThanPush(t *testing.T) {
	main := cssComment.ReplaceAllString(read(t, "js/main.js"), "")

	_, body, ok := strings.Cut(main, "function applyFilter(")
	if !ok {
		t.Fatal("main.js has no applyFilter")
	}
	block, _, _ := strings.Cut(body, "\n}")
	if !strings.Contains(block, "setQuery") {
		t.Error("applyFilter does not replace the query")
	}
	if strings.Contains(block, "navigate(") && !strings.Contains(block, "setQuery") {
		t.Error("applyFilter pushes a history entry for a filter change")
	}

	router := read(t, "js/router.js")
	if !strings.Contains(router, "history.pushState") || !strings.Contains(router, "history.replaceState") {
		t.Error("the router must be able to both push and replace")
	}
}

// "Show these" has to show exactly those. Carrying the filter already in
// force would silently AND with the new one and show nothing — which is
// the bug this guards.
func TestJumpToTorrentsStartsFromACleanFilter(t *testing.T) {
	main := read(t, "js/main.js")

	_, body, ok := strings.Cut(main, "function jumpToTorrents(")
	if !ok {
		t.Fatal("main.js has no jumpToTorrents")
	}
	block, _, _ := strings.Cut(body, "\n}")

	if strings.Contains(block, "...store.filter") {
		t.Error("jumpToTorrents carries the existing filter over; it must start clean")
	}
	if !strings.Contains(block, "...patch") {
		t.Error("jumpToTorrents does not apply the requested filter")
	}
}

// The API base must be resolved against the application root. Resolving it
// against the document breaks the moment a page has a path of its own:
// /content/<key> would ask for /content/api/v1/...
func TestAPIBaseIsNotDocumentRelative(t *testing.T) {
	api := cssComment.ReplaceAllString(read(t, "js/api.js"), "")

	if strings.Contains(api, "window.location.href)") {
		t.Error("api.js still resolves its base against the document")
	}
	if !strings.Contains(api, "resolve(") {
		t.Error("api.js does not resolve its base through the router")
	}
	if !strings.Contains(read(t, "js/router.js"), "import.meta.url") {
		t.Error("the router does not derive the base from its own module URL")
	}
}
