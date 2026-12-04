"""Whether a release found on another tracker is content already held.

A pure function over two file lists: what is on disk (a torrent's files as
qBittorrent has them, or a folder) and what the release's .torrent says.
Three answers, of different strengths:

* **proven** — the release's piece hashes are the held torrent's: the
  same bytes, cut the same way. Files pair by position, which is safe:
  identical pieces mean an identical byte stream and identical file
  boundaries.
* **exact** — every file of the release is held, at its size: the same
  files, or fewer (a release without the sample). Files pair by size, a
  tie settled by name. Nothing would be downloaded; only a recheck can say
  the bytes agree.
* **partial** — every file of the release but small ones (an .nfo, a
  sample) is held, and what is held reaches the threshold. The rest would
  be downloaded, so it may only be added somewhere of its own.

Paths may differ in any of them — a renamed folder, a renamed file — and
the mapping says where each of the release's files is on disk.
"""

from __future__ import annotations

import difflib
from dataclasses import dataclass, field
from typing import Any

from tm.content.keys import piece_digest
from tm.models import MATCH_EXACT, MATCH_NONE, MATCH_PARTIAL, MATCH_PROVEN
from tm.torrentfile import Meta

__all__ = ["Comparison", "LocalFile", "PartialRules", "compare", "local_files"]


@dataclass(frozen=True, slots=True)
class LocalFile:
    """A held file: its path under the save path, '/'-separated."""

    path: str
    size: int


@dataclass(frozen=True, slots=True)
class PartialRules:
    #: The share of the release's bytes that must be held.
    threshold: float = 0.98
    #: A missing file larger than this rules a partial match out.
    small_file_bytes: int = 1024 * 1024


@dataclass(slots=True)
class Comparison:
    kind: str = MATCH_NONE
    #: (the release's path, the held path), for every file held.
    mapping: list[tuple[str, str]] = field(default_factory=list)
    #: The release's files not held: (path, size).
    missing: list[tuple[str, int]] = field(default_factory=list)
    matched_bytes: int = 0
    total_bytes: int = 0
    reason: str = ""

    @property
    def renamed(self) -> bool:
        return any(a != b for a, b in self.mapping)

    @property
    def fraction(self) -> float:
        return self.matched_bytes / self.total_bytes if self.total_bytes else 0.0

    def evidence(self) -> dict[str, Any]:
        return {
            "mapping": [list(pair) for pair in self.mapping],
            "missing": [list(pair) for pair in self.missing],
            "matched_bytes": self.matched_bytes,
            "total_bytes": self.total_bytes,
            "fraction": round(self.fraction, 6),
            "reason": self.reason,
        }


def _is_padding(path: str, size: int) -> bool:
    parts = path.split("/")
    return size == 0 or any(p == ".pad" or p.startswith("_____padding_file") for p in parts)


def local_files(entries: list[dict[str, Any]]) -> list[LocalFile]:
    """qBittorrent's file list for a torrent, in the torrent's order, as
    held files: padding and empty files left out, as the content keys do."""
    ordered = sorted(entries, key=lambda e: int(e.get("index", 0)))
    out = []
    for entry in ordered:
        path, size = str(entry.get("name") or "").replace("\\", "/"), int(entry.get("size") or 0)
        if not _is_padding(path, size):
            out.append(LocalFile(path=path, size=size))
    return out


def _base(path: str) -> str:
    return path.rsplit("/", 1)[-1].lower()


def _closeness(a: str, b: str) -> float:
    if _base(a) == _base(b):
        return 2.0
    return difflib.SequenceMatcher(None, _base(a), _base(b)).ratio()


def _pair_by_size(
    wanted: list[tuple[str, int]], held: list[LocalFile]
) -> tuple[list[tuple[str, str]], list[tuple[str, int]]]:
    """Each wanted file to an unused held file of its size, the closest
    name first; what found none is missing."""
    by_size: dict[int, list[LocalFile]] = {}
    for f in held:
        by_size.setdefault(f.size, []).append(f)
    # Every candidate pairing, the best names first, so a good pair is not
    # taken by a worse one that happened to come earlier.
    options = sorted(
        (
            (_closeness(path, f.path), i, j)
            for i, (path, size) in enumerate(wanted)
            for j, f in enumerate(by_size.get(size, []))
        ),
        key=lambda o: -o[0],
    )
    taken_wanted: dict[int, LocalFile] = {}
    taken_held: set[tuple[int, int]] = set()
    for _, i, j in options:
        size = wanted[i][1]
        if i in taken_wanted or (size, j) in taken_held:
            continue
        taken_wanted[i] = by_size[size][j]
        taken_held.add((size, j))
    mapping = [
        (path, taken_wanted[i].path) for i, (path, _) in enumerate(wanted) if i in taken_wanted
    ]
    missing = [(path, size) for i, (path, size) in enumerate(wanted) if i not in taken_wanted]
    return mapping, missing


def compare(
    held: list[LocalFile],
    held_digest: str,
    release: Meta,
    *,
    partial: PartialRules | None = None,
) -> Comparison:
    """How ``release`` compares with the ``held`` files, whose piece digest
    is ``held_digest`` ('' for a folder, which has none). ``partial`` None
    leaves partial matches out."""
    wanted = [(release.disk_path(f), f.length) for f in release.content_files]
    total = sum(size for _, size in wanted)
    out = Comparison(total_bytes=total)
    if not wanted or not held:
        out.reason = "no files to compare"
        return out

    same_shape = len(wanted) == len(held) and sorted(s for _, s in wanted) == sorted(
        f.size for f in held
    )
    if (
        held_digest
        and same_shape
        and piece_digest(release.piece_length, release.pieces) == held_digest
        and all(size == f.size for (_, size), f in zip(wanted, held, strict=True))
    ):
        out.kind = MATCH_PROVEN
        out.mapping = [(path, f.path) for (path, _), f in zip(wanted, held, strict=True)]
        out.matched_bytes = total
        return out

    mapping, missing = _pair_by_size(wanted, held)
    out.mapping, out.missing = mapping, missing
    out.matched_bytes = total - sum(size for _, size in missing)
    if not missing:
        out.kind = MATCH_EXACT
        return out
    if partial is None:
        out.reason = f"{len(missing)} of its {len(wanted)} files are not held"
        return out
    big = [path for path, size in missing if size > partial.small_file_bytes]
    if big:
        out.reason = f"{len(big)} missing file(s) are larger than the small-file limit"
        return out
    if not mapping or out.fraction < partial.threshold:
        out.reason = f"only {out.fraction:.1%} of it is held"
        return out
    out.kind = MATCH_PARTIAL
    return out
