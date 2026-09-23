"""Preparing an upload: templates, rendering and the warnings.

The tool prepares and never submits, so the thing worth defending is that
what it hands over is *accurate* — especially the warnings, which are how an
operator finds out the infohash did not change before a tracker tells them.
"""

from __future__ import annotations

import pytest

from tm.models import TrackerRef, UploadTemplate
from tm.torrentfile import File, Meta
from tm.upload import (
    DEFAULT_DESCRIPTION,
    DEFAULT_TITLE,
    Release,
    TemplateInvalid,
    filename_for,
    human_bytes,
    release_from,
    render,
    validate,
)
from tm.upload.template import MAX_LISTED_FILES


def meta(count: int = 2) -> Meta:
    return Meta(
        name="Some.Release.2024.2160p.REMUX-GRP",
        piece_length=16384,
        pieces=b"\x01" * 20,
        private=True,
        files=[File(path=["R", f"f{i}.mkv"], length=1000 * (i + 1)) for i in range(count)],
    )


# ── Sizes ────────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("value", "text"),
    [
        (0, "0 B"),
        (-1, "0 B"),
        (512, "512 B"),
        (1024, "1.00 KiB"),
        (1536, "1.50 KiB"),
        (1024**3, "1.00 GiB"),
        (68719476736, "64.00 GiB"),
    ],
)
def test_human_bytes(value: int, text: str) -> None:
    assert human_bytes(value) == text


# ── Building the release ─────────────────────────────────────────────────


def test_release_from_counts_content_only() -> None:
    """Padding is an encoding choice; it does not belong in a description."""
    padded = Meta(
        name="R",
        files=[
            File(path=["R", "a.mkv"], length=900),
            File(path=[".pad", "124"], length=124),
        ],
    )
    release = release_from(padded, TrackerRef(slug="hd", name="HD"))
    assert release.file_count == 1
    assert release.size == 900


def test_files_are_listed_largest_first() -> None:
    """The files a reader cares about come first, so the tail that gets cut
    is the one nobody misses."""
    release = release_from(meta(3), TrackerRef(slug="hd"))
    assert [f.size for f in release.files] == [3000, 2000, 1000]


def test_a_huge_pack_is_truncated_with_a_count() -> None:
    """A description listing ten thousand files is one no tracker accepts
    and no human reads."""
    release = release_from(meta(MAX_LISTED_FILES + 25), TrackerRef(slug="hd"))
    assert len(release.files) == MAX_LISTED_FILES
    assert release.more_files == 25


# ── Rendering ────────────────────────────────────────────────────────────


def test_default_title_is_the_release_name() -> None:
    release = release_from(meta(), TrackerRef(slug="hd"))
    assert render("title", DEFAULT_TITLE, release) == "Some.Release.2024.2160p.REMUX-GRP"


def test_default_description_states_only_what_is_known() -> None:
    """No invented technical detail: the tool never reads the files."""
    release = release_from(meta(2), TrackerRef(slug="hd", name="HD"))
    out = render("description", DEFAULT_DESCRIPTION, release)
    assert "[b]Some.Release.2024.2160p.REMUX-GRP[/b]" in out
    assert "2 files" in out
    assert "[*]R/f1.mkv" in out
    # Nothing was pasted, so these sections are absent rather than empty.
    assert "MediaInfo" not in out
    assert "Screenshots" not in out


def test_pasted_fields_appear_when_present() -> None:
    release = release_from(meta(), TrackerRef(slug="hd"))
    release.mediainfo = "General\nFormat: Matroska"
    release.screenshots = "[img]https://example/1.png[/img]"
    out = render("description", DEFAULT_DESCRIPTION, release)
    assert "[b]MediaInfo[/b]" in out
    assert "Format: Matroska" in out
    assert "[b]Screenshots[/b]" in out


def test_singular_file_count_reads_correctly() -> None:
    release = release_from(meta(1), TrackerRef(slug="hd"))
    out = render("description", DEFAULT_DESCRIPTION, release)
    assert "1 file," in out
    assert "1 files" not in out


def test_a_custom_template_can_use_the_helpers() -> None:
    release = release_from(meta(), TrackerRef(slug="hd", name="Example HD"))
    out = render("title", "{{ name | upper }} @ {{ tracker.name }}", release)
    assert out == "SOME.RELEASE.2024.2160P.REMUX-GRP @ Example HD"


def test_a_broken_template_is_a_validation_error_not_a_crash() -> None:
    """It shows up in the editor rather than at upload time."""
    with pytest.raises(TemplateInvalid):
        render("title", "{{ unclosed", Release(name="X"))


def test_a_go_template_is_reported_precisely() -> None:
    """The Go build rendered {{ .Name }}. Silently emitting that into a
    tracker's title field would be worse than refusing."""
    with pytest.raises(TemplateInvalid, match="Go template syntax"):
        render("title", "{{ .Name }}", Release(name="X"))


def test_the_sandbox_blocks_attribute_escapes() -> None:
    """A template is data in the database: it renders what it was given and
    reaches nothing else."""
    with pytest.raises(TemplateInvalid):
        render("title", "{{ name.__class__.__mro__ }}", Release(name="X"))


def test_validate_accepts_the_defaults() -> None:
    validate(UploadTemplate(tracker="hd"))


def test_validate_rejects_a_broken_pair() -> None:
    with pytest.raises(TemplateInvalid):
        validate(UploadTemplate(tracker="hd", title_format="{% for %}"))


# ── Filenames ────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("name", "expected"),
    [
        ("Some.Release-GRP", "Some.Release-GRP.hd.torrent"),
        ("Some Release GRP", "Some.Release.GRP.hd.torrent"),
        ("../../etc/passwd", "etc.passwd.hd.torrent"),
        ("", "release.hd.torrent"),
        ("///", "release.hd.torrent"),
    ],
)
def test_filename_is_safe_and_tracker_scoped(name: str, expected: str) -> None:
    """Scoped by tracker so two prepared uploads of one release do not
    overwrite each other, and sanitised because it becomes a filename."""
    assert filename_for(name, "hd") == expected


def test_a_very_long_name_is_capped() -> None:
    out = filename_for("x" * 500, "hd")
    assert len(out) < 200
    assert out.endswith(".hd.torrent")


def test_filename_never_contains_a_path_separator() -> None:
    assert "/" not in filename_for("a/b/c", "hd")
