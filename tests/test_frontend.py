"""Invariants the frontend depends on but nothing else enforces.

There is no build step and no type checker over `tm/web/`, so facts that
have to agree across an HTML file, a CSS file and a JS module are checked
here instead. Each of these has been wrong at least once, and each time the
symptom was visual and the cause was three files away.
"""

from __future__ import annotations

import re
from pathlib import Path

import pytest

WEB = Path(__file__).resolve().parent.parent / "tm" / "web"


def read(*parts: str) -> str:
    return (WEB / Path(*parts)).read_text()


# ── The torrent table's column count ─────────────────────────────────────


def css_track_list() -> list[str]:
    """The `--table-cols` grid tracks, with comments stripped."""
    source = read("css", "tokens.css")
    match = re.search(r"--table-cols:(.*?);", source, re.S)
    assert match, "--table-cols not found in tokens.css"
    body = re.sub(r"/\*.*?\*/", " ", match.group(1), flags=re.S)
    # minmax(a, b) is one track but contains a comma, so it is folded first.
    body = re.sub(r"minmax\([^)]*\)", "TRACK", body)
    return body.split()


def js_columns() -> list[str]:
    source = read("js", "table.js")
    match = re.search(r"const COLUMNS = \[(.*?)\n\];", source, re.S)
    assert match, "COLUMNS not found in table.js"
    return re.findall(r"cls:\s*'([^']+)'", match.group(1))


def header_cells() -> list[str]:
    source = read("index.html")
    match = re.search(r'<table[^>]*class="torrents".*?</thead>', source, re.S)
    assert match, "the torrent table's thead was not found"
    return re.findall(r"<th\b", match.group(0))


def test_column_counts_agree_in_three_places() -> None:
    """The header row, every body row and the grid track list are three
    separate definitions of the same list. When they disagree the header
    sits at a different width from the cells under it, which reads as a
    broken table rather than a miscount."""
    tracks, columns, headers = css_track_list(), js_columns(), header_cells()
    assert len(tracks) == len(columns) == len(headers), (
        f"--table-cols has {len(tracks)}, COLUMNS has {len(columns)}, <th> count is {len(headers)}"
    )


def test_table_min_equals_the_sum_of_the_fixed_tracks() -> None:
    """`--table-min` is the width below which the table scrolls rather than
    squashing. If it drifts from the track total the table either scrolls
    too early or squashes anyway."""
    source = read("css", "tokens.css")
    declared = re.search(r"--table-min:\s*(\d+)px", source)
    assert declared, "--table-min not found"

    fixed = sum(int(t[:-2]) for t in css_track_list() if t.endswith("px"))
    # The one flexible track has a 150px floor.
    floor = re.search(r"minmax\((\d+)px", re.sub(r"/\*.*?\*/", " ", source, flags=re.S))
    assert floor, "the flexible track's minimum was not found"
    assert fixed + int(floor.group(1)) == int(declared.group(1))


def test_the_spacer_row_out_specifies_the_generic_row_rule() -> None:
    """The virtualised table's scroll height comes from a spacer row. A
    generic `tbody tr` rule that out-specifies it silently costs the table
    its scroll height, and the list simply stops halfway."""
    source = read("css", "table.css")
    assert "tbody tr.spacer-row" in source, (
        "the spacer rule must name tbody and the class, or the generic row rule wins on specificity"
    )


# ── Accessibility ────────────────────────────────────────────────────────


def test_the_table_carries_its_aria_roles() -> None:
    """The table is laid out with CSS grid rather than table layout, which
    removes the implicit roles a real table would have had."""
    html = read("index.html")
    assert 'role="table"' in html or 'role="grid"' in html
    source = read("js", "table.js")
    assert "role: 'row'" in source
    assert "role: 'cell'" in source


def test_the_spacer_row_is_hidden_from_assistive_technology() -> None:
    """It exists only to give the scroll container height."""
    source = read("js", "table.js")
    assert "'aria-hidden': 'true'" in source
    assert "role: 'presentation'" in source


# ── Routing ──────────────────────────────────────────────────────────────


def test_navigation_entries_are_real_links() -> None:
    """Middle-click, ctrl-click and copy-link-address have to work. A div
    with a click handler breaks all three and looks fine while doing it."""
    html = read("index.html")
    routes = re.findall(r"<(\w+)[^>]*data-route", html)
    assert routes, "no data-route elements found"
    assert set(routes) == {"a"}, f"non-anchor navigation elements: {set(routes)}"


def test_the_api_base_is_not_document_relative() -> None:
    """A document-relative base works only while every page lives at the
    root. The first page with a path of its own would request
    /content/<key>/api/v1/torrents."""
    source = read("js", "api.js")
    assert "import.meta.url" in source or "router" in source, (
        "api.js must derive its base from the module URL, not the document"
    )
    assert not re.search(r"fetch\(\s*['\"]api/", source), (
        "a bare relative 'api/...' resolves against the document, not the app root"
    )


def test_filter_changes_replace_rather_than_push() -> None:
    """Otherwise Back steps backwards through the operator's typing instead
    of returning them to the page they came from."""
    source = read("js", "router.js")
    match = re.search(r"export function setQuery\([^)]*\)\s*\{(.*?)\n\}", source, re.S)
    assert match, "setQuery not found in router.js"
    assert "replace: true" in match.group(1)


def test_jumping_to_the_torrent_table_starts_from_a_clean_filter() -> None:
    """Merging a content-group filter over whatever was already set ANDs the
    two together and shows nothing — which looks like the group is empty."""
    source = read("js", "main.js")
    match = re.search(r"function jumpToTorrents\([^)]*\)\s*\{(.*?)\n\}", source, re.S)
    assert match, "jumpToTorrents not found in main.js"
    body = match.group(1)
    assert "store.filter.sort" in body, "the sort should be carried over"
    assert "...store.filter" not in body, (
        "spreading the existing filter restores the keys this is meant to clear"
    )


# ── Colour ───────────────────────────────────────────────────────────────


def test_every_colour_token_has_a_light_definition() -> None:
    """A token defined only inside a dark-mode or [data-theme] block is
    undefined for everyone else, and renders as nothing."""
    source = read("css", "tokens.css")
    # The bare :root block, before any media query or attribute selector.
    root = re.search(r":root\s*\{(.*?)\n\}", source, re.S)
    assert root, ":root block not found"
    light = set(re.findall(r"(--[\w-]+)\s*:", root.group(1)))

    for block in re.findall(
        r"(?:@media[^{]*\{\s*)?:root(?:\:not)?\([^)]*\)\s*\{(.*?)\n\s*\}", source, re.S
    ):
        for token in re.findall(r"(--[\w-]+)\s*:", block):
            assert token in light, f"{token} is defined only in a conditional block"


def test_the_body_has_an_explicit_background() -> None:
    """The page is rendered inside a host that paints its own ground behind
    a transparent page."""
    source = read("css", "base.css")
    assert re.search(r"body\s*\{[^}]*background", source, re.S)


@pytest.mark.parametrize("path", ["index.html", "login.html"])
def test_the_pages_declare_a_charset_and_viewport(path: str) -> None:
    html = read(path)
    assert "charset" in html.lower()
    assert "viewport" in html.lower()


def test_the_login_page_needs_no_module_script() -> None:
    """A broken script must not lock the operator out of a service they are
    trying to debug."""
    html = read("login.html")
    assert 'type="module"' not in html, "login.html must work without ES modules"


def test_main_declares_its_state_before_init_runs() -> None:
    """init() routes synchronously, before its first await. A module-level
    `let` below the init() call is still in its temporal dead zone then,
    and the first route of every page load threw on it — silently, as an
    unhandled rejection, leaving a directly opened page without its loader.
    """
    source = read("js", "main.js")
    call = re.search(r"^init\(\)", source, re.M)
    assert call, "the init() call was not found in main.js"
    late = re.findall(r"^let (\w+)", source[call.end() :], re.M)
    assert not late, f"declared after init() runs: {late}"


# ── Settings tabs ────────────────────────────────────────────────────────


def test_every_settings_tab_has_one_panel_and_every_panel_a_tab() -> None:
    """A tab with no panel shows an empty page; a panel with no tab can
    never be reached — and looks fine in the HTML, which is why it is
    checked here."""
    html = read("index.html")
    tabs = re.findall(r'data-tab="([\w-]+)"', html)
    panels = re.findall(r'data-tab-panel="([\w-]+)"', html)
    assert tabs, "no settings tabs found"
    assert sorted(tabs) == sorted(panels), f"tabs {tabs} vs panels {panels}"
    assert len(set(tabs)) == len(tabs), "a tab is listed twice"
    default = re.search(r"DEFAULT_TAB = '([\w-]+)'", read("js", "settings.js"))
    assert default and default.group(1) in tabs
