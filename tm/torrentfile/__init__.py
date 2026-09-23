"""Reading and rewriting .torrent files.

The infohash is the SHA-1 of the info dictionary's *raw* bytes, so the
decoder records where those bytes are and the rewriter splices them through
untouched. Re-encoding would normalise key order and silently change the
identity of the torrent.
"""

from tm.torrentfile.bencode import BencodeError, Raw, decode, decode_torrent, encode
from tm.torrentfile.meta import File, Info, Meta, NotATorrentError, parse, parse_meta
from tm.torrentfile.rewrite import RewriteOptions, Rewritten, rewrite

__all__ = [
    "BencodeError",
    "File",
    "Info",
    "Meta",
    "NotATorrentError",
    "Raw",
    "RewriteOptions",
    "Rewritten",
    "decode",
    "decode_torrent",
    "encode",
    "parse",
    "parse_meta",
    "rewrite",
]
