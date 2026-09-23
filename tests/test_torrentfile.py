"""Bencode, .torrent parsing and rewriting.

The property these tests exist to defend: the infohash is the SHA-1 of the
info dictionary's *raw* bytes. Any code path that re-encodes those bytes
when it did not mean to produces a different torrent, and the symptom is a
tracker rejecting an upload or a client refusing to cross-seed — a long way
from the cause.
"""

from __future__ import annotations

import hashlib

import pytest

from tm.torrentfile import (
    BencodeError,
    NotATorrentError,
    Raw,
    RewriteOptions,
    decode,
    encode,
    parse,
    parse_meta,
    rewrite,
)

# ── Fixtures ─────────────────────────────────────────────────────────────


def pieces(count: int) -> bytes:
    return bytes(range(20)) * count


def single_file_torrent(
    *, name: bytes = b"Some.Release.1080p", length: int = 1024, **extra: object
) -> bytes:
    info: dict[bytes, object] = {
        b"name": name,
        b"length": length,
        b"piece length": 16384,
        b"pieces": pieces(2),
    }
    info.update(extra)  # type: ignore[arg-type]
    return encode({b"announce": b"https://tracker.example/abc123/announce", b"info": info})


def multi_file_torrent(files: list[tuple[list[bytes], int, bytes]] | None = None) -> bytes:
    entries = files or [
        ([b"Some.Release", b"a.mkv"], 900, b""),
        ([b"Some.Release", b"b.nfo"], 124, b""),
    ]
    return encode(
        {
            b"announce": b"https://tracker.example/abc123/announce",
            b"announce-list": [[b"https://tracker.example/abc123/announce"], [b"udp://x.example"]],
            b"info": {
                b"name": b"Some.Release",
                b"piece length": 16384,
                b"pieces": pieces(2),
                b"private": 1,
                b"files": [
                    {b"path": path, b"length": length, **({b"attr": attr} if attr else {})}
                    for path, length, attr in entries
                ],
            },
        }
    )


# ── Bencode ──────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("value", "wire"),
    [
        (0, b"i0e"),
        (42, b"i42e"),
        (-42, b"i-42e"),
        (b"", b"0:"),
        (b"spam", b"4:spam"),
        ([], b"le"),
        ([b"a", 1], b"l1:ai1ee"),
        ({}, b"de"),
        ({b"a": 1}, b"d1:ai1ee"),
    ],
)
def test_encode(value: object, wire: bytes) -> None:
    assert encode(value) == wire


@pytest.mark.parametrize(
    ("wire", "value"),
    [
        (b"i0e", 0),
        (b"i-42e", -42),
        (b"4:spam", b"spam"),
        (b"le", []),
        (b"l1:ai1ee", [b"a", 1]),
        (b"d1:ai1ee", {b"a": 1}),
    ],
)
def test_decode(wire: bytes, value: object) -> None:
    assert decode(wire) == value


def test_dictionary_keys_are_sorted_bytewise() -> None:
    """Canonical order is what makes two encoders agree on one infohash."""
    assert encode({b"b": 1, b"a": 2, b"C": 3}) == b"d1:Ci3e1:ai2e1:bi1ee"


def test_byte_strings_survive_non_utf8() -> None:
    """The pieces blob is raw SHA-1 bytes; decoding it as text would
    corrupt it beyond repair."""
    blob = bytes(range(256))
    assert decode(encode(blob)) == blob


def test_binary_pieces_round_trip_through_a_torrent() -> None:
    data = single_file_torrent()
    assert parse_meta(data).pieces == pieces(2)


@pytest.mark.parametrize(
    "wire",
    [
        b"",
        b"x",
        b"i1",
        b"ie",
        b"iae",
        b"4:ab",
        b"-1:a",
        b"l",
        b"d",
        b"d1:a",
        b"i01e",
        b"i-0e",
    ],
)
def test_decode_rejects_malformed(wire: bytes) -> None:
    with pytest.raises(BencodeError):
        decode(wire)


def test_decode_rejects_trailing_bytes() -> None:
    with pytest.raises(BencodeError, match="trailing"):
        decode(b"i1ejunk")


def test_encode_refuses_a_bool() -> None:
    """Bencode has no boolean; writing i1e for True would be a guess."""
    with pytest.raises(BencodeError, match="bool"):
        encode({b"private": True})


def test_encode_refuses_an_unknown_type() -> None:
    with pytest.raises(BencodeError, match="cannot bencode"):
        encode({b"x": 1.5})


def test_raw_is_written_through_verbatim() -> None:
    """Raw subclasses bytes, so the bytes branch must not swallow it."""
    assert encode({b"info": Raw(b"d1:ai1ee")}) == b"d4:infod1:ai1eee"


# ── Parsing ──────────────────────────────────────────────────────────────


def test_parse_reads_identity() -> None:
    info = parse(single_file_torrent())
    assert info.name == "Some.Release.1080p"
    assert len(info.infohash) == 40
    assert int(info.infohash, 16) >= 0


def test_infohash_is_sha1_of_the_raw_info_span() -> None:
    data = single_file_torrent()
    meta = parse_meta(data)
    start, end = meta.info_span
    assert meta.infohash == hashlib.sha1(data[start:end]).hexdigest()
    assert data[start] == ord("d") and data[end - 1] == ord("e")


def test_parse_and_parse_meta_agree_on_the_hash() -> None:
    for data in (single_file_torrent(), multi_file_torrent()):
        assert parse(data).infohash == parse_meta(data).infohash


def test_a_nested_info_key_does_not_confuse_the_span() -> None:
    """Only the top-level info dictionary is the one that gets hashed."""
    data = encode(
        {
            b"info": {b"name": b"real", b"length": 1, b"piece length": 16384, b"pieces": pieces(1)},
            b"extra": {b"info": {b"name": b"decoy"}},
        }
    )
    assert parse(data).name == "real"


def test_single_file_torrent_normalises_to_one_entry() -> None:
    meta = parse_meta(single_file_torrent(name=b"Movie.mkv", length=4096))
    assert [f.name for f in meta.files] == ["Movie.mkv"]
    assert meta.total_length == 4096


def test_multi_file_torrent_keeps_path_components() -> None:
    meta = parse_meta(multi_file_torrent())
    assert [f.path for f in meta.files] == [["Some.Release", "a.mkv"], ["Some.Release", "b.nfo"]]
    assert meta.total_length == 1024
    assert meta.private is True


def test_announce_list_is_flattened_and_deduplicated() -> None:
    meta = parse_meta(multi_file_torrent())
    assert meta.announce == ["https://tracker.example/abc123/announce", "udp://x.example"]


def test_piece_count() -> None:
    assert parse_meta(single_file_torrent()).piece_count == 2


@pytest.mark.parametrize("data", [b"", b"not bencode", b"i1e", b"d3:abci1ee"])
def test_parse_rejects_non_torrents(data: bytes) -> None:
    with pytest.raises(NotATorrentError):
        parse(data)


def test_undecodable_name_does_not_break_parsing() -> None:
    """Torrents are supposed to be UTF-8 and plenty are not. A name that
    will not decode must not make the whole torrent unreadable."""
    meta = parse_meta(single_file_torrent(name=b"\xff\xfe broken"))
    assert meta.name  # replacement characters, but present
    assert len(meta.infohash) == 40


# ── Padding files ────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("path", "length", "attr", "padding"),
    [
        ([b"Some.Release", b"a.mkv"], 900, b"", False),
        ([b"Some.Release", b"a.mkv"], 0, b"", True),
        ([b"Some.Release", b"a.mkv"], 900, b"p", True),
        ([b".pad", b"1234"], 1234, b"", True),
        ([b"_____padding_file_0", b"x"], 512, b"", True),
    ],
)
def test_padding_detection(path: list[bytes], length: int, attr: bytes, padding: bool) -> None:
    meta = parse_meta(multi_file_torrent([(path, length, attr)]))
    assert meta.files[0].is_padding is padding


def test_content_files_excludes_padding() -> None:
    """The same release with and without pad files must compare equal, or
    grouping splits apart exactly the cross-seeds it is looking for."""
    meta = parse_meta(
        multi_file_torrent(
            [
                ([b"R", b"a.mkv"], 900, b""),
                ([b".pad", b"124"], 124, b""),
                ([b"R", b"b.nfo"], 124, b""),
            ]
        )
    )
    assert [f.name for f in meta.content_files] == ["R/a.mkv", "R/b.nfo"]
    assert len(meta.files) == 3


# ── Rewriting ────────────────────────────────────────────────────────────


def test_rewrite_preserves_the_infohash_when_info_is_untouched() -> None:
    """This is the whole reason the raw span is recorded."""
    data = multi_file_torrent()
    before = parse(data).infohash
    out = rewrite(data, RewriteOptions(announce=["https://new.example/xyz/announce"]))
    assert out.info_changed is False
    assert out.infohash == before
    assert out.previous_infohash == before
    assert parse(out.data).infohash == before


def test_rewrite_replaces_the_announce() -> None:
    out = rewrite(
        multi_file_torrent(), RewriteOptions(announce=["https://new.example/xyz/announce"])
    )
    assert parse_meta(out.data).announce == ["https://new.example/xyz/announce"]


def test_rewrite_drops_the_old_announce_even_with_no_replacement() -> None:
    """Shipping a torrent that still announces to the tracker it came from
    would leak that tracker's passkey to whoever downloads it."""
    out = rewrite(multi_file_torrent(), RewriteOptions())
    assert parse_meta(out.data).announce == []
    assert b"abc123" not in out.data


def test_setting_source_changes_the_infohash_deliberately() -> None:
    data = multi_file_torrent()
    out = rewrite(data, RewriteOptions(source="HDX"))
    assert out.info_changed is True
    assert out.infohash != out.previous_infohash
    assert parse(out.data).infohash == out.infohash


def test_setting_private_changes_the_infohash() -> None:
    out = rewrite(multi_file_torrent(), RewriteOptions(private=False))
    assert out.info_changed is True
    assert parse_meta(out.data).private is False


def test_private_none_leaves_the_flag_alone() -> None:
    out = rewrite(multi_file_torrent(), RewriteOptions(announce=["https://n.example/a"]))
    assert parse_meta(out.data).private is True
    assert out.info_changed is False


def test_comment_and_created_by_do_not_change_the_infohash() -> None:
    """They live outside the info dictionary."""
    data = multi_file_torrent()
    out = rewrite(data, RewriteOptions(comment="hello", created_by="tm/0.1"))
    assert out.infohash == parse(data).infohash
    assert out.info_changed is False


def test_rewrite_keeps_the_file_list_intact() -> None:
    out = rewrite(multi_file_torrent(), RewriteOptions(source="HDX"))
    meta = parse_meta(out.data)
    assert [f.name for f in meta.files] == ["Some.Release/a.mkv", "Some.Release/b.nfo"]
    assert meta.pieces == pieces(2)
    assert meta.piece_length == 16384


def test_rewrite_output_is_canonical_and_stable() -> None:
    """Two rewrites with the same options must be byte-identical, or the
    infohash is not a function of the content."""
    data = multi_file_torrent()
    opts = RewriteOptions(announce=["https://n.example/a"], source="HDX")
    assert rewrite(data, opts).data == rewrite(data, opts).data


def test_rewrite_rejects_a_non_torrent() -> None:
    with pytest.raises(NotATorrentError):
        rewrite(b"not bencode", RewriteOptions())
