"""Parse the frontend module graph without a JavaScript toolchain.

The frontend has no build step, which is a deliberate constraint: a
contributor with only the project's own toolchain must be able to change
the UI. The cost is that nothing catches a syntax error or a broken import
before the browser does — a stray paren in ``search.js`` once shipped
undetected because no tool ever parsed the file.

This walks the import graph from an entry module, parses every file with
tree-sitter, and reports syntax errors, imports that resolve to nothing,
and modules no one reaches. It replaces the Go tool that wrapped esbuild,
and like that one it needs no Node.js.

    python -m tools.jscheck tm/web/js/main.js
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

try:
    import tree_sitter_javascript
    from tree_sitter import Language, Node, Parser
except ImportError:  # pragma: no cover - a clear message beats a traceback
    sys.exit("jscheck: install the dev extras first:  pip install -e '.[dev]'")

# Static import and re-export forms. A dynamic import() with a computed
# specifier is not resolvable by any static tool and is intentionally
# ignored rather than guessed at.
_SPECIFIER = re.compile(
    r"""^\s*(?:import\s+(?:[^'"]*?\s+from\s+)?|export\s+(?:\*|\{[^}]*\})\s+from\s+)['"](?P<path>[^'"]+)['"]""",
    re.MULTILINE,
)


class Problem(Exception):
    pass


def _syntax_errors(node: Node, source: bytes, path: Path) -> list[str]:
    """Collect every ERROR/MISSING node, with a line number and the text."""
    out: list[str] = []
    stack = [node]
    while stack:
        current = stack.pop()
        if current.type == "ERROR" or current.is_missing:
            line = current.start_point[0] + 1
            snippet = source[current.start_byte : current.end_byte][:60].decode("utf-8", "replace")
            kind = "missing token" if current.is_missing else "syntax error"
            out.append(f"{path}:{line}: {kind} near {snippet!r}")
            continue
        if current.has_error:
            stack.extend(current.children)
    return out


def check(entry: Path) -> list[str]:
    """Walk the graph from ``entry``; return a list of problems."""
    parser = Parser(Language(tree_sitter_javascript.language()))
    root = entry.parent

    problems: list[str] = []
    seen: set[Path] = set()
    queue = [entry]

    while queue:
        path = queue.pop()
        resolved = path.resolve()
        if resolved in seen:
            continue
        seen.add(resolved)

        try:
            source = path.read_bytes()
        except OSError as err:
            problems.append(f"{path}: cannot read: {err}")
            continue

        tree = parser.parse(source)
        if tree.root_node.has_error:
            problems.extend(_syntax_errors(tree.root_node, source, path))

        for match in _SPECIFIER.finditer(source.decode("utf-8", "replace")):
            spec = match.group("path")
            if not spec.startswith("."):
                # A bare specifier would need a bundler or an import map,
                # and the whole point here is that neither exists.
                line = source[: match.start()].count(b"\n") + 1
                problems.append(
                    f"{path}:{line}: bare import {spec!r} cannot resolve without a bundler"
                )
                continue
            target = (path.parent / spec).resolve()
            if not target.exists():
                line = source[: match.start()].count(b"\n") + 1
                problems.append(f"{path}:{line}: import {spec!r} resolves to nothing")
                continue
            queue.append(target)

    # Anything in the directory the graph never reaches is either dead or a
    # module someone forgot to wire up; both are worth knowing about.
    on_disk = {p.resolve() for p in root.glob("*.js")}
    for orphan in sorted(on_disk - seen):
        problems.append(
            f"{orphan.relative_to(Path.cwd()) if orphan.is_relative_to(Path.cwd()) else orphan}: not reachable from {entry.name}"
        )

    return problems


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1:
        print(__doc__, file=sys.stderr)
        return 2

    entry = Path(args[0])
    if not entry.is_file():
        print(f"jscheck: no such entry module: {entry}", file=sys.stderr)
        return 2

    problems = check(entry)
    for problem in problems:
        print(problem, file=sys.stderr)
    if problems:
        print(f"jscheck: {len(problems)} problem(s)", file=sys.stderr)
        return 1

    print(f"jscheck: {entry} and its imports parse cleanly")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
