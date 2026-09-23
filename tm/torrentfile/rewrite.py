"""Rewriting a .torrent for another tracker.

When nothing inside the info dictionary changes, its original bytes are
spliced through untouched: re-encoding would normalise key order and
silently change the infohash. When something does change — a source flag, a
private flag — the dictionary is re-encoded canonically and the new hash is
returned, because that is the point of the change.
"""

from __future__ import annotations

import hashlib
from dataclasses import dataclass, field
from typing import Any

from tm.torrentfile.bencode import BencodeError, Raw, encode
from tm.torrentfile.meta import NotATorrentError, decode_checked, parse

__all__ = ["RewriteOptions", "Rewritten", "rewrite"]


@dataclass(slots=True)
class RewriteOptions:
    """Describes a .torrent rewritten for another tracker.

    Setting ``source`` or ``private`` edits the info dictionary, which
    **changes the infohash**. That is usually the intent — many trackers
    require a hash unique to them — but it means the result is a different
    torrent, not the same one with a new announce.
    """

    #: Replaces the announce URL and the announce-list. Empty leaves the
    #: torrent with no announce at all, which most trackers fill in
    #: themselves on upload.
    announce: list[str] = field(default_factory=list)
    #: Sets ``info.source``, the field trackers use to force a unique
    #: infohash.
    source: str = ""
    #: Sets ``info.private``. ``None`` leaves it as it was.
    private: bool | None = None
    #: Cosmetic and outside the info dict, so they never affect the infohash.
    comment: str = ""
    created_by: str = ""


@dataclass(slots=True)
class Rewritten:
    """The result of a rewrite."""

    data: bytes = b""
    #: The hash of the *rewritten* torrent.
    infohash: str = ""
    #: What it was before.
    previous_infohash: str = ""
    #: Whether the info dictionary was edited, and so whether this is a
    #: different torrent from the one that went in.
    info_changed: bool = False


def rewrite(data: bytes, opt: RewriteOptions) -> Rewritten:
    """Produce a .torrent for another tracker."""
    root, info, span = decode_checked(data)

    out = Rewritten(previous_infohash=hashlib.sha1(data[span[0] : span[1]]).hexdigest())

    next_root: dict[bytes, Any] = dict(root)

    # The old announce must go even when no new one is supplied: shipping a
    # torrent that still announces to the tracker it came from would leak
    # that tracker's passkey to whoever downloads it.
    next_root.pop(b"announce", None)
    next_root.pop(b"announce-list", None)
    if opt.announce:
        next_root[b"announce"] = opt.announce[0].encode()
        next_root[b"announce-list"] = [[url.encode()] for url in opt.announce]

    if opt.comment:
        next_root[b"comment"] = opt.comment.encode()
    if opt.created_by:
        next_root[b"created by"] = opt.created_by.encode()

    out.info_changed = bool(opt.source) or opt.private is not None
    if not out.info_changed:
        next_root[b"info"] = Raw(data[span[0] : span[1]])
        out.infohash = out.previous_infohash
    else:
        edited: dict[bytes, Any] = dict(info)
        if opt.source:
            edited[b"source"] = opt.source.encode()
        if opt.private is not None:
            edited[b"private"] = 1 if opt.private else 0
        try:
            encoded = encode(edited)
        except BencodeError as err:
            raise NotATorrentError(f"re-encoding the info dictionary: {err}") from err
        out.infohash = hashlib.sha1(encoded).hexdigest()
        next_root[b"info"] = Raw(encoded)

    try:
        out.data = encode(next_root)
    except BencodeError as err:
        raise NotATorrentError(f"encoding the torrent: {err}") from err

    # Cheap self-check: the thing we just produced must parse back to the
    # hash we claim it has. A rewriter that silently emits something
    # unreadable would be discovered by a tracker, not by us.
    check = parse(out.data)
    if check.infohash != out.infohash:
        raise NotATorrentError(
            f"rewritten torrent hashes to {check.infohash}, expected {out.infohash}"
        )
    return out
