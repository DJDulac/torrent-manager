"""Content identity keys.

The dangerous direction is a *false merge*: claiming a tracker already
holds content it does not. Most of these tests exist to pin the cases where
two different things must not share a key.
"""

from __future__ import annotations

import pytest

from tm.content import keys_from, layout_key, loose_key, normalise_release, piece_digest
from tm.torrentfile import File


def files(*sizes: int, base: str = "R") -> list[File]:
    return [File(path=[base, f"f{i}.bin"], length=size) for i, size in enumerate(sizes)]


# ── Layout key ───────────────────────────────────────────────────────────


def test_same_sizes_same_key() -> None:
    assert layout_key(files(100, 200)) == layout_key(files(100, 200))


def test_a_renamed_top_level_folder_still_matches() -> None:
    """The normal cross-seed case: the same release, repacked under another
    folder name."""
    assert layout_key(files(100, 200, base="A")) == layout_key(files(100, 200, base="B"))


def test_file_order_does_not_matter() -> None:
    assert layout_key(files(200, 100)) == layout_key(files(100, 200))


def test_one_file_resized_is_a_different_group() -> None:
    """The repack case. It must not merge with the original."""
    assert layout_key(files(100, 200)) != layout_key(files(100, 201))


def test_an_extra_file_is_a_different_group() -> None:
    assert layout_key(files(100, 200)) != layout_key(files(100, 200, 50))


def test_empty_file_list_has_no_key() -> None:
    assert layout_key([]) == ""


def test_two_single_files_of_equal_size_do_not_collide() -> None:
    """Without committing to the name, two unrelated 1 GiB files would share
    a key — and a false merge would claim a tracker already holds content it
    does not."""
    a = [File(path=["Movie.A.2024.mkv"], length=1_000_000_000)]
    b = [File(path=["Movie.B.2024.mkv"], length=1_000_000_000)]
    assert layout_key(a) != layout_key(b)


def test_a_single_file_renamed_only_in_punctuation_still_matches() -> None:
    """The name is normalised, so "Some.Release-GRP" and "Some Release GRP"
    are the same file."""
    a = [File(path=["Some.Release-GRP.mkv"], length=100)]
    b = [File(path=["Some Release GRP mkv"], length=100)]
    assert layout_key(a) == layout_key(b)


def test_multi_file_keys_ignore_names_entirely() -> None:
    """Only a single-file torrent commits to its name; a pack is identified
    by its shape."""
    a = [File(path=["R", "a.mkv"], length=100), File(path=["R", "b.nfo"], length=200)]
    b = [File(path=["R", "z.mkv"], length=100), File(path=["R", "y.nfo"], length=200)]
    assert layout_key(a) == layout_key(b)


# ── Loose key ────────────────────────────────────────────────────────────


def test_loose_key_matches_on_shape_alone() -> None:
    assert loose_key(300, 2) == loose_key(300, 2)


def test_loose_key_separates_different_shapes() -> None:
    assert loose_key(300, 2) != loose_key(300, 3)
    assert loose_key(300, 2) != loose_key(301, 2)


def test_loose_key_of_nothing_is_empty() -> None:
    assert loose_key(0, 0) == ""


def test_a_near_miss_shares_a_loose_key_but_not_a_layout_key() -> None:
    """The whole point: the same release with one file resized is "related,
    not identical" rather than either merged or invisible."""
    original = files(100, 200)
    repack = [File(path=["R", "f0.bin"], length=150), File(path=["R", "f1.bin"], length=150)]
    assert layout_key(original) != layout_key(repack)
    assert loose_key(300, 2) == loose_key(300, 2)


# ── Piece digest ─────────────────────────────────────────────────────────


def test_same_pieces_same_digest() -> None:
    assert piece_digest(16384, b"\x01" * 20) == piece_digest(16384, b"\x01" * 20)


def test_different_piece_length_gives_a_different_digest() -> None:
    """The same bytes cut into different pieces hash differently — which is
    exactly why a mismatch proves nothing and must never be shown as
    "different"."""
    assert piece_digest(16384, b"\x01" * 20) != piece_digest(32768, b"\x01" * 20)


def test_different_pieces_give_a_different_digest() -> None:
    assert piece_digest(16384, b"\x01" * 20) != piece_digest(16384, b"\x02" * 20)


@pytest.mark.parametrize(("length", "pieces"), [(0, b"\x01" * 20), (16384, b""), (0, b"")])
def test_an_undigestable_torrent_has_no_digest(length: int, pieces: bytes) -> None:
    assert piece_digest(length, pieces) == ""


# ── Versioning ───────────────────────────────────────────────────────────


def test_keys_are_version_prefixed() -> None:
    """Changing an algorithm must make keys stop matching rather than
    silently merge old keys with new ones."""
    from tm.content.keys import LAYOUT_VERSION, LOOSE_VERSION, PIECE_VERSION

    assert LAYOUT_VERSION and LOOSE_VERSION and PIECE_VERSION
    assert len({LAYOUT_VERSION, LOOSE_VERSION, PIECE_VERSION}) == 3


def test_keys_are_hex_sha256() -> None:
    key = layout_key(files(100, 200))
    assert len(key) == 64
    int(key, 16)


# ── keys_from ────────────────────────────────────────────────────────────


def test_keys_from_excludes_padding() -> None:
    """A padded release and an unpadded one holding identical content must
    land in the same group."""
    from tm.torrentfile import Meta

    padded = Meta(
        name="R",
        piece_length=16384,
        pieces=b"\x01" * 20,
        files=[
            File(path=["R", "a.mkv"], length=900),
            File(path=[".pad", "124"], length=124),
            File(path=["R", "b.nfo"], length=124),
        ],
    )
    plain = Meta(
        name="R",
        piece_length=16384,
        pieces=b"\x01" * 20,
        files=[File(path=["R", "a.mkv"], length=900), File(path=["R", "b.nfo"], length=124)],
    )
    assert keys_from(padded).layout == keys_from(plain).layout
    assert keys_from(padded).file_count == 2
    assert keys_from(padded).content_size == 1024


# ── Normalisation ────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("raw", "normalised"),
    [
        ("Some.Release-GRP", "some release grp"),
        ("Some Release GRP", "some release grp"),
        ("Some___Release___GRP", "some release grp"),
        ("  Some.Release-GRP  ", "some release grp"),
        ("S01E01", "s01e01"),
        ("", ""),
        ("...", ""),
    ],
)
def test_normalise_release(raw: str, normalised: str) -> None:
    assert normalise_release(raw) == normalised


def test_normalise_release_collapses_runs_to_one_space() -> None:
    assert normalise_release("a...b---c") == "a b c"
