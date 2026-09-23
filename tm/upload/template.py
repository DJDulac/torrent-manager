"""Rendering the title and description for a prepared upload.

It prepares and never submits. There is no tracker login anywhere here and
no per-site code: each tracker's rules are data an operator fills in once,
so adding a tracker is a form rather than a release.

The tool cannot produce mediainfo or screenshots, because it never reads a
file. Those are fields the operator pastes, and they are remembered against
the *content* rather than the tracker, so the second upload of the same
release is quick.

**Template engine.** The Go build used ``text/template`` (``{{ .Name }}``).
This uses Jinja2 in a sandboxed environment, which is both the idiomatic
Python choice and a stricter one — a template is operator-written, but it
still should not be able to reach attributes it was never offered. The
syntax differs, so :func:`validate` detects a Go-style template and says so
plainly rather than rendering something wrong.
"""

from __future__ import annotations

from dataclasses import dataclass, field

from jinja2 import TemplateError
from jinja2.sandbox import SandboxedEnvironment

from tm.models import TrackerRef, UploadTemplate
from tm.torrentfile import Meta

__all__ = [
    "DEFAULT_DESCRIPTION",
    "DEFAULT_TITLE",
    "MAX_LISTED_FILES",
    "File",
    "Release",
    "TemplateInvalid",
    "human_bytes",
    "release_from",
    "render",
    "validate",
]

#: Caps the file list a template can render. A pack with ten thousand files
#: would produce a description no tracker will accept and no human will
#: read, so the tail becomes a count.
MAX_LISTED_FILES = 200

UNITS = ("B", "KiB", "MiB", "GiB", "TiB", "PiB")


class TemplateInvalid(Exception):
    """A template that will not parse or render."""


def human_bytes(n: int) -> str:
    """Format a size for a description."""
    if n <= 0:
        return "0 B"
    value = float(n)
    index = 0
    while value >= 1024 and index < len(UNITS) - 1:
        value /= 1024
        index += 1
    if index == 0:
        return f"{n} {UNITS[index]}"
    return f"{value:.2f} {UNITS[index]}"


@dataclass(slots=True)
class File:
    """One entry in a rendered description."""

    name: str
    size: int

    @property
    def size_human(self) -> str:
        return human_bytes(self.size)


@dataclass(slots=True)
class Release:
    """What a template renders against."""

    #: The release name as the torrent carries it.
    name: str = ""
    #: What will go in the tracker's title field, already rendered —
    #: templates can use it to keep the two consistent.
    title: str = ""

    size: int = 0
    file_count: int = 0
    #: Capped; ``more_files`` is how many were left off.
    files: list[File] = field(default_factory=list)
    more_files: int = 0

    piece_length: int = 0
    private: bool = False

    #: Where this is going.
    tracker: TrackerRef = field(default_factory=TrackerRef)
    #: Names the trackers that already hold this content.
    source: list[str] = field(default_factory=list)

    category: str = ""

    # Pasted by the operator; empty unless they filled it in.
    mediainfo: str = ""
    nfo: str = ""
    screenshots: str = ""
    notes: str = ""

    @property
    def size_human(self) -> str:
        return human_bytes(self.size)


#: Used when a tracker has no title format of its own.
DEFAULT_TITLE = "{{ name }}"

#: Used when a tracker has no template of its own, so a tracker works
#: before anyone has written one. It states only what is actually known —
#: no invented technical detail.
DEFAULT_DESCRIPTION = """[b]{{ name }}[/b]

[b]Contents[/b]
{{ file_count }} file{% if file_count != 1 %}s{% endif %}, {{ size_human }}
[list]
{%- for f in files %}
[*]{{ f.name }} — {{ f.size_human }}
{%- endfor %}
{%- if more_files %}
[*]… and {{ more_files }} more
{%- endif %}
[/list]
{%- if mediainfo %}

[b]MediaInfo[/b]
[code]{{ mediainfo }}[/code]
{%- endif %}
{%- if nfo %}

[b]NFO[/b]
[code]{{ nfo }}[/code]
{%- endif %}
{%- if screenshots %}

[b]Screenshots[/b]
{{ screenshots }}
{%- endif %}
{%- if notes %}

{{ notes }}
{%- endif %}
"""


def _environment() -> SandboxedEnvironment:
    """A sandboxed environment with the helpers the Go build exposed.

    Sandboxed because a template is data in the database: it should render
    what it was given and reach nothing else.
    """
    env = SandboxedEnvironment(autoescape=False, keep_trailing_newline=False)
    env.filters["bytes"] = human_bytes
    env.filters["upper"] = str.upper
    env.filters["lower"] = str.lower
    env.filters["trim"] = str.strip
    return env


def _looks_like_go_template(text: str) -> bool:
    """Whether this is a Go ``text/template``, which no longer renders.

    Detected so the editor can say what to change, rather than silently
    emitting ``.Name`` into a tracker's title field.
    """
    return "{{ ." in text or "{{." in text or "{{-" in text


def render(name: str, text: str, release: Release) -> str:
    """Render one template against a release.

    Templates are operator-written and run on the operator's own server
    against their own data, so the risk is a typo rather than an attacker;
    a parse error is reported as a validation failure so it shows up in the
    editor rather than at upload time.
    """
    if _looks_like_go_template(text):
        raise TemplateInvalid(
            f"template {name} uses Go template syntax ({{{{ .Field }}}}); "
            "this build renders Jinja2 — write {{ field }} in lowercase, "
            "and {% for f in files %} instead of {{ range .Files }}"
        )
    try:
        template = _environment().from_string(text)
        out = template.render(
            name=release.name,
            title=release.title,
            size=release.size,
            size_human=release.size_human,
            file_count=release.file_count,
            files=release.files,
            more_files=release.more_files,
            piece_length=release.piece_length,
            private=release.private,
            tracker=release.tracker,
            source=release.source,
            category=release.category,
            mediainfo=release.mediainfo,
            nfo=release.nfo,
            screenshots=release.screenshots,
            notes=release.notes,
        )
    except TemplateError as err:
        raise TemplateInvalid(f"template {name}: {err}") from err
    return out.strip()


def validate(template: UploadTemplate) -> None:
    """Check a template pair without rendering anything real, so the editor
    can refuse to save something that would fail later."""
    sample = Release(
        name="Some.Release.2024.2160p.REMUX-GRP",
        title="Some.Release.2024.2160p.REMUX-GRP",
        size=68719476736,
        file_count=2,
        files=[File(name="video.mkv", size=68719476736), File(name="info.nfo", size=4096)],
        tracker=TrackerRef(slug="example", name="Example"),
        source=["Another Tracker"],
    )
    render("title", template.title_format.strip() or DEFAULT_TITLE, sample)
    render("description", template.description.strip() or DEFAULT_DESCRIPTION, sample)


def release_from(meta: Meta, tracker: TrackerRef) -> Release:
    """Build the template data from a parsed torrent."""
    content = meta.content_files
    release = Release(
        name=meta.name,
        file_count=len(content),
        piece_length=meta.piece_length,
        private=meta.private,
        tracker=tracker,
        size=sum(f.length for f in content),
    )
    # Largest first: the files a reader cares about come first, and the tail
    # that gets cut is the one nobody misses.
    ordered = sorted(content, key=lambda f: f.length, reverse=True)
    release.files = [File(name=f.name, size=f.length) for f in ordered[:MAX_LISTED_FILES]]
    release.more_files = max(0, len(ordered) - MAX_LISTED_FILES)
    return release
