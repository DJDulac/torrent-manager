"""Bencode, decoded and encoded.

Two things here are load-bearing and easy to get subtly wrong.

**Byte strings stay bytes.** Bencode has no text type: every "string" is a
byte string. The Go build could treat them as ``string`` because a Go string
*is* a byte slice, but a Python ``str`` is Unicode, and decoding the
``pieces`` blob — twenty raw SHA-1 bytes per piece — as UTF-8 would corrupt
it beyond repair. So the decoder yields ``bytes`` for every byte string,
dictionary keys included, and callers decode to text only where the spec
actually says text.

**The info dictionary's raw bytes are recorded, not re-encoded.** A
torrent's infohash is the SHA-1 of the info dictionary exactly as it appears
in the file. Re-encoding it would normalise key order and silently produce a
different torrent, so the decoder notes where those bytes start and end and
anything rewriting a torrent splices them through untouched.
"""

from __future__ import annotations

from typing import Any

__all__ = ["BencodeError", "Raw", "decode", "decode_torrent", "encode"]


class BencodeError(ValueError):
    """Malformed bencode."""


class Raw(bytes):
    """Pre-encoded bytes, written through verbatim.

    This is how the info dictionary is copied byte-for-byte when nothing
    inside it changed, which is the only way to keep the infohash.
    """

    __slots__ = ()


class _Decoder:
    """A single-pass reader that records the top-level info dict's span."""

    __slots__ = ("buf", "depth", "info_span", "pos")

    def __init__(self, buf: bytes) -> None:
        self.buf = buf
        self.pos = 0
        self.depth = 0
        self.info_span: tuple[int, int] | None = None

    def value(self) -> Any:
        if self.pos >= len(self.buf):
            raise BencodeError("unexpected end of input")
        char = self.buf[self.pos]
        if char == 0x64:  # 'd'
            return self.dictionary()
        if char == 0x6C:  # 'l'
            return self.list()
        if char == 0x69:  # 'i'
            return self.integer()
        if 0x30 <= char <= 0x39:  # '0'-'9'
            return self.byte_string()
        raise BencodeError(f"unexpected byte {chr(char)!r} at offset {self.pos}")

    def dictionary(self) -> dict[bytes, Any]:
        self.pos += 1  # 'd'
        self.depth += 1
        out: dict[bytes, Any] = {}
        try:
            while True:
                if self.pos >= len(self.buf):
                    raise BencodeError("unterminated dictionary")
                if self.buf[self.pos] == 0x65:  # 'e'
                    self.pos += 1
                    return out
                key = self.byte_string()
                start = self.pos
                value = self.value()
                # Only the top-level info dictionary matters, and recording
                # it at depth 1 avoids matching a nested "info" key deeper
                # in the file.
                if self.depth == 1 and key == b"info":
                    self.info_span = (start, self.pos)
                out[key] = value
        finally:
            self.depth -= 1

    def list(self) -> list[Any]:
        self.pos += 1  # 'l'
        out: list[Any] = []
        while True:
            if self.pos >= len(self.buf):
                raise BencodeError("unterminated list")
            if self.buf[self.pos] == 0x65:  # 'e'
                self.pos += 1
                return out
            out.append(self.value())

    def integer(self) -> int:
        self.pos += 1  # 'i'
        end = self.buf.find(b"e", self.pos)
        if end < 0:
            raise BencodeError("unterminated integer")
        text = self.buf[self.pos : end]
        try:
            value = int(text)
        except ValueError as err:
            raise BencodeError(f"bad integer at offset {self.pos}") from err
        # "i-0e" and leading zeros are invalid per the spec, and a torrent
        # that carries them was not written by anything trustworthy.
        if text != b"0" and (text.startswith(b"0") or text.startswith(b"-0")):
            raise BencodeError(f"non-canonical integer {text!r} at offset {self.pos}")
        self.pos = end + 1
        return value

    def byte_string(self) -> bytes:
        colon = self.buf.find(b":", self.pos)
        if colon < 0:
            raise BencodeError("unterminated string length")
        try:
            length = int(self.buf[self.pos : colon])
        except ValueError as err:
            raise BencodeError(f"bad string length at offset {self.pos}") from err
        if length < 0:
            raise BencodeError(f"negative string length at offset {self.pos}")
        start = colon + 1
        if start + length > len(self.buf):
            raise BencodeError("string runs past end of input")
        self.pos = start + length
        return self.buf[start : start + length]


def decode(data: bytes) -> Any:
    """Decode one bencoded value. Trailing bytes are an error."""
    decoder = _Decoder(data)
    value = decoder.value()
    if decoder.pos != len(data):
        raise BencodeError(f"{len(data) - decoder.pos} trailing bytes after the top-level value")
    return value


def decode_torrent(data: bytes) -> tuple[dict[bytes, Any], dict[bytes, Any], tuple[int, int]]:
    """Decode a .torrent, returning the root, the info dict and its span.

    Trailing bytes are tolerated here, unlike :func:`decode`: real torrents
    in the wild occasionally carry padding, and refusing to read one the
    client happily seeds would be unhelpful.
    """
    decoder = _Decoder(data)
    try:
        value = decoder.value()
    except BencodeError:
        raise
    if not isinstance(value, dict):
        raise BencodeError("top level is not a dictionary")
    if decoder.info_span is None:
        raise BencodeError("no info dictionary")
    info = value.get(b"info")
    if not isinstance(info, dict):
        raise BencodeError("info is not a dictionary")
    return value, info, decoder.info_span


def encode(value: Any) -> bytes:
    """Encode a value as bencode.

    Dictionary keys are sorted bytewise, which is what the format requires
    and what makes the encoding canonical — two encoders that disagree on
    key order produce two different infohashes for the same torrent.
    """
    out = bytearray()
    _encode(value, out)
    return bytes(out)


def _encode(value: Any, out: bytearray) -> None:
    # Raw first: it is a bytes subclass, so the bytes branch would swallow it.
    if isinstance(value, Raw):
        out += value
    elif isinstance(value, bytes | bytearray):
        out += str(len(value)).encode()
        out += b":"
        out += value
    elif isinstance(value, str):
        encoded = value.encode()
        out += str(len(encoded)).encode()
        out += b":"
        out += encoded
    elif isinstance(value, bool):
        # Before int, which bool subclasses. Bencode has no boolean, and
        # silently writing i1e for True would be a guess.
        raise BencodeError("cannot bencode a bool; use 0 or 1 explicitly")
    elif isinstance(value, int):
        out += b"i"
        out += str(value).encode()
        out += b"e"
    elif isinstance(value, list | tuple):
        out += b"l"
        for item in value:
            _encode(item, out)
        out += b"e"
    elif isinstance(value, dict):
        keys = [k if isinstance(k, bytes) else str(k).encode() for k in value]
        if len(set(keys)) != len(keys):
            raise BencodeError("duplicate dictionary key")
        pairs = sorted(
            zip(keys, value.values(), strict=True),
            key=lambda pair: pair[0],
        )
        out += b"d"
        for key, item in pairs:
            _encode(key, out)
            _encode(item, out)
        out += b"e"
    else:
        raise BencodeError(f"cannot bencode {type(value).__name__}")
