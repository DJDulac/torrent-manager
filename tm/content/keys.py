"""When two torrents carry the same content.

Three keys do the work, and they are deliberately different strengths:

* **layout** groups. Two torrents with the same layout key hold the same
  files at the same sizes, whatever the folder above them is called.
* **piece digest** verifies. Two torrents with the same digest cover
  byte-identical data, proven from the .torrent alone — no file is ever
  read. A digest that *differs* proves nothing, because a different piece
  length hashes identical bytes differently.
* **loose** only suggests. It catches the near misses — one extra file, a
  renamed single file — that a strict layout key splits apart, so the
  operator can see the difference rather than being told there is none.

Everything here is a pure function over a parsed .torrent.
"""

from __future__ import annotations

import hashlib
from dataclasses import dataclass

from tm.torrentfile import File, Meta

__all__ = [
    "Keys",
    "keys_from",
    "layout_key",
    "loose_key",
    "normalise_release",
    "piece_digest",
]

#: Key algorithm versions. They prefix every digest so that changing an
#: algorithm cannot silently merge old keys with new ones: the keys simply
#: stop matching, and a rescan recomputes them.
LAYOUT_VERSION = "layout1"
LOOSE_VERSION = "loose1"
PIECE_VERSION = "piece1"


@dataclass(frozen=True, slots=True)
class Keys:
    """Everything the scan derives from one .torrent."""

    layout: str = ""
    loose: str = ""
    piece_digest: str = ""
    piece_length: int = 0
    file_count: int = 0
    content_size: int = 0


def keys_from(meta: Meta) -> Keys:
    """Derive every key from a parsed torrent.

    It keys over ``content_files``, not ``files``: padding and zero-length
    entries are an encoding choice of whoever made the torrent, and
    including them splits a padded release from an unpadded one that holds
    identical content.
    """
    files = meta.content_files
    size = sum(f.length for f in files)
    return Keys(
        layout=layout_key(files),
        loose=loose_key(size, len(files)),
        piece_digest=piece_digest(meta.piece_length, meta.pieces),
        piece_length=meta.piece_length,
        file_count=len(files),
        content_size=size,
    )


def layout_key(files: list[File]) -> str:
    """Identify a torrent's content by its file sizes.

    Sizes are sorted, so the order files appear in does not matter, and the
    paths are ignored, so a cross-seed whose top-level folder was renamed —
    the normal case — still matches.

    A single-file torrent additionally commits to its normalised filename.
    Without it, two unrelated files of exactly the same size would share a
    key, and a false merge is the dangerous direction: it would claim a
    tracker already holds content it does not. The cost is that the same
    file published under two different names splits into two groups;
    :func:`loose_key` is what brings those back together as a suggestion.
    """
    if not files:
        return ""
    digest = hashlib.sha256()
    digest.update(f"{LAYOUT_VERSION}\n{len(files)}\n".encode())
    for size in sorted(f.length for f in files):
        digest.update(f"{size}\n".encode())
    if len(files) == 1:
        digest.update(f"{normalise_release(files[0].path[-1])}\n".encode())
    return digest.hexdigest()


def loose_key(total_length: int, file_count: int) -> str:
    """Identify a torrent by its shape alone: how many files, how much data.

    It never groups anything. It exists so the group detail can say "these
    three are related but not identical" — the repack with one file resized,
    the release with an extra sample folder, the single file republished
    under another name. Those are exactly the differences that get an upload
    rejected, so they are worth showing rather than hiding.
    """
    if file_count == 0:
        return ""
    digest = hashlib.sha256()
    digest.update(f"{LOOSE_VERSION}\n{file_count}\n{total_length}\n".encode())
    return digest.hexdigest()


def piece_digest(piece_length: int, pieces: bytes) -> str:
    """Reduce a torrent's piece hashes to one comparable value.

    The piece hashes are the content's own checksum, already computed by
    whoever made the torrent, and qBittorrent hands them over in the
    exported .torrent. Two torrents with the same digest cover
    byte-identical data — proven, with no file ever read.

    The piece length is part of the digest because it has to be: the same
    bytes cut into different pieces hash differently. That is also why a
    mismatch is not evidence of anything, and why callers must present the
    result as "verified identical" or "unverified", never as "different".
    """
    if piece_length <= 0 or not pieces:
        return ""
    digest = hashlib.sha256()
    digest.update(f"{PIECE_VERSION}\n{piece_length}\n".encode())
    digest.update(pieces)
    return digest.hexdigest()


def normalise_release(name: str) -> str:
    """Reduce a release name to a comparable form.

    Lowercase, with every run of punctuation collapsed to a single space, so
    ``Some.Release-GRP`` and ``Some Release GRP`` match.

    It lives here rather than beside the search annotator because two
    normalisers that disagreed would put the same release in one group and a
    different search result — a drift that would be very hard to notice.
    """
    out: list[str] = []
    last_space = True
    for char in name.lower():
        if char.isascii() and char.isalnum():
            out.append(char)
            last_space = False
        elif not last_space:
            out.append(" ")
            last_space = True
    return "".join(out).strip()
