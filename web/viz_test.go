package web

import (
	"regexp"
	"strings"
	"testing"
)

// The chart palette was validated against this app's own surfaces, and the
// run produced obligations rather than just a pass. These tests hold the
// palette to the validated values and keep the obligations honoured, since
// both are the kind of thing a later "small tweak" quietly breaks.

var cssVar = regexp.MustCompile(`--(series-\d|status-[a-z]+|seq-\d+):\s*(#[0-9a-fA-F]{6})`)

// blockVars returns the custom properties declared in the block that
// starts at the given selector.
func blockVars(t *testing.T, css, selector string) map[string]string {
	t.Helper()
	_, rest, ok := strings.Cut(css, selector)
	if !ok {
		t.Fatalf("no %q block in viz.css", selector)
	}
	block, _, ok := strings.Cut(rest, "}")
	if !ok {
		t.Fatalf("the %q block is not terminated", selector)
	}
	out := map[string]string{}
	for _, m := range cssVar.FindAllStringSubmatch(block, -1) {
		out[m[1]] = strings.ToLower(m[2])
	}
	return out
}

func TestCategoricalSlotsAreTheValidatedValues(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/viz.css"), "")

	// Validated: worst adjacent CVD ΔE 9.1 light / 8.4 dark, worst adjacent
	// normal-vision ΔE 19.6 / 19.3, against #ffffff and #1c2028.
	light := map[string]string{
		"series-1": "#2a78d6", "series-2": "#eb6834", "series-3": "#1baf7a",
		"series-4": "#eda100", "series-5": "#e87ba4",
	}
	dark := map[string]string{
		"series-1": "#3987e5", "series-2": "#d95926", "series-3": "#199e70",
		"series-4": "#c98500", "series-5": "#d55181",
	}

	got := blockVars(t, css, ".viz {")
	for slot, want := range light {
		if got[slot] != want {
			t.Errorf("light %s = %q, want the validated %q", slot, got[slot], want)
		}
	}
	// Both dark scopes must carry the dark steps: the media query covers
	// the OS setting, the data-theme scope covers the in-app toggle.
	for _, scope := range []string{`:root:where(:not([data-theme="light"])) .viz {`, `:root[data-theme="dark"] .viz {`} {
		got := blockVars(t, css, scope)
		for slot, want := range dark {
			if got[slot] != want {
				t.Errorf("%s %s = %q, want the validated %q", scope, slot, got[slot], want)
			}
		}
	}
}

// Dark is a selected set of steps, not an automatic flip of the light one.
func TestDarkStepsDifferFromLight(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/viz.css"), "")
	light := blockVars(t, css, ".viz {")
	dark := blockVars(t, css, `:root[data-theme="dark"] .viz {`)

	same := 0
	for slot, value := range light {
		if !strings.HasPrefix(slot, "series-") {
			continue
		}
		if dark[slot] == value {
			same++
		}
	}
	if same == len(dark) {
		t.Fatal("every dark slot equals its light value; the dark set was not stepped for the dark surface")
	}
}

func TestStatusScaleIsTheFixedSet(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/viz.css"), "")
	got := blockVars(t, css, ".viz {")

	// Status never follows the theme: one fixed scale, reserved meaning.
	want := map[string]string{
		"status-good": "#0ca30c", "status-warning": "#fab219",
		"status-serious": "#ec835a", "status-critical": "#d03b3b",
	}
	for role, hex := range want {
		if got[role] != hex {
			t.Errorf("%s = %q, want %q", role, got[role], hex)
		}
	}
	// A status step must never be reused as a series slot.
	for slot, value := range got {
		if !strings.HasPrefix(slot, "series-") {
			continue
		}
		for role, hex := range want {
			if value == hex {
				t.Errorf("%s reuses the %s status colour (%s)", slot, role, hex)
			}
		}
	}
}

// Light-mode aqua, yellow and magenta measured under 3:1 on the white
// surface. The relief rule makes visible labels or a table view mandatory,
// so the distribution bar must ship both.
func TestDistributionShipsReliefForSub3to1Slots(t *testing.T) {
	js := read(t, "js/viz.js")

	_, body, ok := strings.Cut(js, "export function distribution(")
	if !ok {
		t.Fatal("viz.js exports no distribution()")
	}
	block, _, _ := strings.Cut(body, "\n/** White or ink")

	if !strings.Contains(block, "tableView(") {
		t.Error("the distribution bar ships no table view")
	}
	if !strings.Contains(block, "approxTextWidth") {
		t.Error("in-bar labels are not measured before being placed")
	}
	if !strings.Contains(block, "dist-legend") {
		t.Error("the distribution bar ships no legend")
	}
}

// Status warning and serious are sub-3:1 on the light surface, so a status
// colour never carries meaning alone.
func TestStatusSlicesCarryAGlyph(t *testing.T) {
	js := read(t, "js/overview.js")

	_, body, ok := strings.Cut(js, "const RISK_SLOTS = [")
	if !ok {
		t.Fatal("overview.js declares no RISK_SLOTS")
	}
	block, _, _ := strings.Cut(body, "];")

	for _, key := range []string{"none", "watch", "at_risk", "breached"} {
		if !strings.Contains(block, key+"'") && !strings.Contains(block, "'"+key) {
			t.Errorf("RISK_SLOTS is missing %q", key)
		}
	}
	if n := strings.Count(block, "glyph:"); n != 4 {
		t.Fatalf("%d of 4 risk slices carry a glyph; a status colour must never travel alone", n)
	}
}

// A stacked bar separates touching fills with a surface gap, never with a
// stroke drawn around the marks.
func TestStackedFillsUseASurfaceGapNotABorder(t *testing.T) {
	js := read(t, "js/viz.js")
	if !strings.Contains(js, "w - 2") {
		t.Error("no 2px surface gap between stacked fills")
	}
	if strings.Contains(js, "'stroke-width': 1, fill: slice.color") {
		t.Error("stacked fills are separated by a stroke instead of a gap")
	}
}

// Two measures of different magnitude never share a plot: up and down
// throughput are separate tiles.
func TestNoDualAxisChart(t *testing.T) {
	js := read(t, "js/viz.js")
	for _, banned := range []string{"y2Scale", "rightAxis", "secondAxis", "axisRight"} {
		if strings.Contains(js, banned) {
			t.Fatalf("viz.js looks like it grew a second y-scale (%q)", banned)
		}
	}
}

// A large standalone number uses proportional figures; tabular-nums is for
// columns that align vertically.
func TestHeroFigureUsesProportionalFigures(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/viz.css"), "")

	_, rest, ok := strings.Cut(css, ".hero .figure {")
	if !ok {
		t.Fatal("no hero figure rule")
	}
	block, _, _ := strings.Cut(rest, "}")
	if strings.Contains(block, "tabular-nums") {
		t.Error("the hero figure uses tabular-nums, which reads loose at display sizes")
	}
	if !strings.Contains(block, "proportional-nums") {
		t.Error("the hero figure does not declare proportional figures")
	}
	// Exactly one hero per view.
	if n := strings.Count(read(t, "js/overview.js"), "class: 'figure'"); n != 1 {
		t.Fatalf("%d hero figures in the overview; there must be exactly one", n)
	}
}

// Gridlines are solid hairlines one step off the surface. Dashing reads as
// a threshold when it is just a grid.
func TestGridlinesAreSolidHairlines(t *testing.T) {
	css := cssComment.ReplaceAllString(read(t, "css/viz.css"), "")

	_, rest, ok := strings.Cut(css, ".chart .grid line {")
	if !ok {
		t.Fatal("no gridline rule")
	}
	block, _, _ := strings.Cut(rest, "}")
	if strings.Contains(block, "dash") {
		t.Error("gridlines are dashed")
	}
	if !strings.Contains(block, "stroke-width: 1") {
		t.Error("gridlines are not hairlines")
	}
}

// Every chart value stays reachable without hovering.
func TestChartShipsATableView(t *testing.T) {
	js := read(t, "js/viz.js")
	_, body, ok := strings.Cut(js, "export function timeSeries(")
	if !ok {
		t.Fatal("viz.js exports no timeSeries()")
	}
	if !strings.Contains(body, "tableView(") {
		t.Error("the time-series chart ships no table view")
	}
	if !strings.Contains(body, "keydown") || !strings.Contains(body, "'focus'") {
		t.Error("the chart shows no detail on keyboard focus")
	}
}

// Filters sit in one row above the content they scope, never inside a card.
func TestFilterRowSitsAboveTheCards(t *testing.T) {
	html := read(t, "index.html")
	_, view, ok := strings.Cut(html, `id="view-overview"`)
	if !ok {
		t.Fatal("no overview view")
	}
	block, _, _ := strings.Cut(view, "</section>")
	rangeAt := strings.Index(block, `id="overview-range"`)
	bodyAt := strings.Index(block, `id="overview-body"`)
	if rangeAt < 0 || bodyAt < 0 || rangeAt > bodyAt {
		t.Fatal("the range control must come before the dashboard body")
	}
}
