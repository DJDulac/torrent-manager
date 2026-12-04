"""Reading a .torrent.

:func:`parse` reads just enough to identify one — the v1 infohash and the
display name — which is what lets an add report "already on seedbox-nl" as a
duplicate rather than an error. :func:`parse_meta` reads the rest: the file
list, the piece hashes and the announce URLs, which is what content identity
needs.
"""

from __future__ import annotations

import hashlib
from dataclasses import dataclass, field
from typing import Any

from tm.torrentfile.bencode import BencodeError, decode_torrent

__all__ = ["File", "Info", "Meta", "NotATorrentError", "decode_checked", "parse", "parse_meta"]


class NotATorrentError(BencodeError):
    """The bytes are not a valid .torrent."""


def _text(value: Any) -> str:
    """Decode a bencode byte string for display.

    Torrents are supposed to be UTF-8 and plenty are not, so this never
    raises: a name that will not decode is shown with replacement
    characters rather than making the whole torrent unreadable. Nothing
    round-trips through here — rewriting works on the original bytes.
    """
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace")
    return "" if value is None else str(value)


@dataclass(slots=True)
class Info:
    """What one .torrent tells us about its identity."""

    infohash: str = ""
    name: str = ""


@dataclass(slots=True)
class File:
    """One entry of a torrent's file list.

    ``path`` is the component list as the torrent stores it, so a caller can
    join it with whatever separator it needs without guessing where the
    boundaries were.
    """

    path: list[str] = field(default_factory=list)
    length: int = 0
    #: The optional ``info.files[].attr`` string. A "p" in it marks a
    #: padding file, which is layout, not content.
    attr: str = ""

    @property
    def is_padding(self) -> bool:
        """Whether this entry is alignment padding rather than content.

        libtorrent-made torrents optionally insert pad files so each real
        file starts on a piece boundary. The same release published without
        padding has a different file list for identical content, so anything
        comparing content has to ignore these — otherwise it splits apart
        exactly the cross-seeds it is looking for. Zero-length files are
        excluded for the same reason: some creators omit them entirely.
        """
        if self.length == 0:
            return True
        if "p" in self.attr:
            return True
        return any(part == ".pad" or part.startswith("_____padding_file") for part in self.path)

    @property
    def name(self) -> str:
        """The file's path joined with forward slashes."""
        return "/".join(self.path)


@dataclass(slots=True)
class Meta:
    """Everything this module will read from a .torrent.

    Separate from :class:`Info` because the cheap identity path — "which
    torrent is this?" — runs on every add and should not pay for the rest.
    """

    infohash: str = ""
    name: str = ""
    files: list[File] = field(default_factory=list)
    total_length: int = 0
    piece_length: int = 0
    #: The raw concatenated SHA-1 digests, 20 bytes per piece. It is the
    #: content's own checksum: two torrents with the same piece length and
    #: the same pieces cover byte-identical data.
    pieces: bytes = b""
    private: bool = False
    #: One file and no folder: its path is its name, and nothing is above it.
    single_file: bool = False
    announce: list[str] = field(default_factory=list)
    #: The byte range of the info dictionary within the file that was
    #: parsed. Anything rewriting a .torrent must copy these bytes verbatim
    #: to keep the infohash, or re-encode them deliberately when changing
    #: the infohash is the point.
    info_span: tuple[int, int] = (0, 0)

    @property
    def content_files(self) -> list[File]:
        """The files that carry content: padding and zero-length entries
        removed. This is what identity must be computed over; ``files`` is
        the full list, for display."""
        return [f for f in self.files if not f.is_padding]

    def disk_path(self, f: File) -> str:
        """Where ``f`` sits under a save path, laid out as the .torrent
        says: below the torrent's folder, unless it is a single file."""
        return f.name if self.single_file else "/".join([self.name, *f.path])

    @property
    def piece_count(self) -> int:
        return len(self.pieces) // 20


def decode_checked(data: bytes) -> tuple[dict[bytes, Any], dict[bytes, Any], tuple[int, int]]:
    """Decode a .torrent, reporting failure as :class:`NotATorrentError`."""
    try:
        return decode_torrent(data)
    except BencodeError as err:
        raise NotATorrentError(f"not a valid .torrent file: {err}") from err


def _infohash(data: bytes, span: tuple[int, int]) -> str:
    """The SHA-1 of the info dictionary's *raw* bytes.

    Hashing the raw span rather than a re-encoding is the whole point: a
    re-encode would normalise key order and change the hash.
    """
    return hashlib.sha1(data[span[0] : span[1]]).hexdigest()


def parse(data: bytes) -> Info:
    """Extract the infohash and name."""
    _, info, span = decode_checked(data)
    return Info(infohash=_infohash(data, span), name=_text(info.get(b"name")))


def parse_meta(data: bytes) -> Meta:
    """Extract everything: identity, the file list, the piece hashes and
    the announce URLs.

    It decodes the same tree :func:`parse` does — the extra cost is reading
    fields that were already in memory, not a second pass.
    """
    root, info, span = decode_checked(data)

    out = Meta(
        infohash=_infohash(data, span),
        name=_text(info.get(b"name")),
        info_span=span,
    )

    piece_length = info.get(b"piece length")
    if isinstance(piece_length, int):
        out.piece_length = piece_length

    pieces = info.get(b"pieces")
    if isinstance(pieces, bytes):
        out.pieces = pieces

    private = info.get(b"private")
    out.private = private == 1

    out.files = _file_list(info, out.name)
    out.single_file = not isinstance(info.get(b"files"), list)
    out.total_length = sum(f.length for f in out.files)
    out.announce = _announce_list(root)
    return out


def _file_list(info: dict[bytes, Any], name: str) -> list[File]:
    """Normalise both torrent shapes into one.

    A single-file torrent has ``info.length`` and no ``info.files``; its
    path is its name.
    """
    raw = info.get(b"files")
    if not isinstance(raw, list):
        length = info.get(b"length")
        length = length if isinstance(length, int) else 0
        if length == 0 and not name:
            return []
        return [File(path=[name], length=length)]

    out: list[File] = []
    for entry in raw:
        if not isinstance(entry, dict):
            continue
        length = entry.get(b"length")
        length = length if isinstance(length, int) else 0
        attr = entry.get(b"attr")
        components = entry.get(b"path")
        if not isinstance(components, list):
            continue
        path = [_text(c) for c in components if isinstance(c, bytes)]
        if not path:
            continue
        out.append(File(path=path, length=length, attr=_text(attr) if attr else ""))
    return out


def _announce_list(root: dict[bytes, Any]) -> list[str]:
    """Collect every announce URL, preferring announce-list (which is
    tiered) and falling back to the single announce key."""
    out: list[str] = []
    seen: set[str] = set()

    def add(value: Any) -> None:
        if not isinstance(value, bytes):
            return
        url = _text(value)
        if not url or url in seen:
            return
        seen.add(url)
        out.append(url)

    add(root.get(b"announce"))
    tiers = root.get(b"announce-list")
    if isinstance(tiers, list):
        for tier in tiers:
            if isinstance(tier, list):
                for entry in tier:
                    add(entry)
    return out
