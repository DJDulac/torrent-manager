"""The frontend module-graph check.

The frontend has no build step, so this tool is the only thing between a
syntax error and a blank page. A check that cannot fail is worse than no
check, so most of these tests assert that it *does* fail.
"""

from __future__ import annotations

from pathlib import Path

import pytest

from tools.jscheck import check

REPO = Path(__file__).resolve().parent.parent
FRONTEND = REPO / "tm" / "web" / "js" / "main.js"


def write(root: Path, **modules: str) -> None:
    for name, source in modules.items():
        (root / f"{name}.js").write_text(source)


def test_the_real_frontend_parses_cleanly() -> None:
    assert check(FRONTEND) == []


def test_the_real_frontend_reaches_every_module() -> None:
    """Every module in web/js must be reachable from main.js. An orphan is
    either dead code or something someone forgot to wire up."""
    problems = [p for p in check(FRONTEND) if "not reachable" in p]
    assert problems == []


def test_detects_a_syntax_error(tmp_path) -> None:
    write(tmp_path, main="export function go() { helper( ; }")
    problems = check(tmp_path / "main.js")
    assert any("main.js:1" in p for p in problems)


def test_detects_an_import_that_resolves_to_nothing(tmp_path) -> None:
    write(tmp_path, main="import { gone } from './missing.js';")
    problems = check(tmp_path / "main.js")
    assert any("resolves to nothing" in p for p in problems)


def test_detects_an_orphan_module(tmp_path) -> None:
    write(tmp_path, main="export const a = 1;", orphan="export const b = 2;")
    problems = check(tmp_path / "main.js")
    assert any("not reachable" in p for p in problems)


def test_detects_a_bare_specifier(tmp_path) -> None:
    """There is no bundler and no import map, so a bare specifier is a
    module that will 404 in the browser."""
    write(tmp_path, main="import { render } from 'preact';")
    problems = check(tmp_path / "main.js")
    assert any("bare import" in p for p in problems)


def test_follows_the_graph_transitively(tmp_path) -> None:
    write(
        tmp_path,
        main="import { b } from './b.js';",
        b="import { c } from './c.js';\nexport const b = c;",
        c="export const c = ) ;",
    )
    problems = check(tmp_path / "main.js")
    assert any("c.js" in p for p in problems)


def test_survives_an_import_cycle(tmp_path) -> None:
    """A cycle is legal in ES modules; the walker must terminate."""
    write(
        tmp_path,
        main="import { b } from './b.js';\nexport const a = 1;",
        b="import { a } from './main.js';\nexport const b = a;",
    )
    assert check(tmp_path / "main.js") == []


def test_understands_re_export_form(tmp_path) -> None:
    write(tmp_path, main="export * from './missing.js';")
    problems = check(tmp_path / "main.js")
    assert any("resolves to nothing" in p for p in problems)


@pytest.mark.parametrize(
    "source",
    [
        "import './side-effect.js';",
        "import a from './side-effect.js';",
        "import { a, b } from './side-effect.js';",
        "import * as ns from './side-effect.js';",
        'import { a } from "./side-effect.js";',
    ],
)
def test_recognises_every_import_spelling(tmp_path, source: str) -> None:
    write(tmp_path, main=source)
    problems = check(tmp_path / "main.js")
    assert any("resolves to nothing" in p for p in problems), f"missed: {source}"
