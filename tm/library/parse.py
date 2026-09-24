"""Turn a release name into the work it belongs to.

What one row of the library is depends on the subcategory's kind: a movie is
its title and year, a series is the show (with the season and episode kept
on the release), music is artist and album, a book is the series (with the
volume kept on the release), and anything else is the cleaned name.

The key is what releases are matched on — two releases whose names produce
the same key in the same subcategory share a work. It is deliberately
coarse: accents, case and punctuation do not count, so "Amélie" and
"Amelie", "Some.Show" and "Some Show" are one work.

Parsing costs milliseconds a name (guessit is thorough), which is fine per
release and not fine for a few thousand on the event loop. Callers filing
many at once go through :func:`parse_many` in a worker thread.
"""

from __future__ import annotations

import re
import unicodedata
from collections.abc import Iterable
from dataclasses import dataclass
from typing import Any

from guessit import guessit

from tm.content.keys import normalise_release
from tm.models import KIND_BOOK, KIND_MOVIE, KIND_MUSIC, KIND_SERIES

__all__ = ["Parsed", "clean_name", "key_for", "parse", "parse_many", "title_key"]


@dataclass(frozen=True, slots=True)
class Parsed:
    """Where a release sits: which work, and where within it."""

    title: str
    key: str
    year: int = 0
    season: int | None = None
    # Set only for a multi-season pack (S01-S03).
    season_to: int | None = None
    # Episodes for a series, volumes for a book.
    episode_from: int | None = None
    # Set only for a range (S01E03E04, Tome 1 à 4).
    episode_to: int | None = None


_EXTENSION = re.compile(
    r"\.(mkv|mp4|avi|m4v|mov|wmv|ts|iso|img|zip|rar|7z|tar|gz|cbz|cbr|cb7|pdf|epub|mobi|azw3|djvu"
    r"|flac|mp3|m4a|m4b|ogg|opus|wav|exe|msi|dmg|apk|pkg|deb|appimage|nfo|torrent)$",
    re.IGNORECASE,
)
_BRACKETED = re.compile(r"\[[^\]]*\]|\{[^}]*\}")
_YEAR = re.compile(r"\b(19\d{2}|20\d{2})\b")
_MARKER = r"(?:tome|t|vol(?:ume)?|v|n[°o]|#)"
_VOLUME = re.compile(
    # "T12", "Tome 1 à 4", and "T01 à T07" — the second number may repeat
    # the marker.
    rf"\b{_MARKER}\s*\.?\s*(\d{{1,4}})(?:\s*(?:à|a|-|to|&)\s*(?:{_MARKER}\s*\.?\s*)?(\d{{1,4}}))?\b",
    re.IGNORECASE,
)
# An uploader's or team's tag in front of the name: "(BDX) Sunstone",
# "[ALBUMX] Omphalos". Short, and first — a parenthesis further in is part
# of the title ("Le Peuple des Brumes (Intégrale)").
_LEADING_TAG = re.compile(r"^\s*[\[(][^\])]{1,12}[\])]\s*")


def unaccent(text: str) -> str:
    """``Amélie`` → ``Amelie``: decompose, then drop the combining marks."""
    return "".join(c for c in unicodedata.normalize("NFKD", text) if not unicodedata.combining(c))


def title_key(text: str) -> str:
    """The comparable form of a title. Accent-, case- and
    punctuation-insensitive, via the same normaliser the content groups
    use, so the two never disagree about what "the same name" is."""
    return normalise_release(unaccent(text))


def clean_name(name: str) -> str:
    """A release name made readable: the file extension dropped, dots and
    underscores turned back into spaces."""
    name = _EXTENSION.sub("", name.strip())
    # Only separators that stand between words: "Mr. Robot" keeps its dot
    # where a space already follows it.
    name = re.sub(r"(?<=\S)[._](?=\S)", " ", name)
    return re.sub(r"\s+", " ", name).strip()


def _int_range(value: Any) -> tuple[int | None, int | None]:
    """guessit gives an int, a list of ints, or nothing."""
    if isinstance(value, int):
        return value, None
    if isinstance(value, list):
        numbers = sorted(v for v in value if isinstance(v, int))
        if numbers:
            return numbers[0], (numbers[-1] if numbers[-1] != numbers[0] else None)
    return None, None


def _guess(text: str, kind: str) -> dict[str, Any]:
    try:
        return dict(guessit(text, {"type": kind}))
    except Exception:
        # guessit raises on the odd pathological name; that release simply
        # falls back to its cleaned name rather than failing a whole batch.
        return {}


def _movie(name: str, hint: str) -> Parsed:
    guess = _guess(hint or name, "movie")
    title = str(guess.get("title") or clean_name(hint or name))
    year = guess.get("year")
    if not isinstance(year, int) and hint:
        # A clean title often carries no year; the release name usually does.
        year = _guess(name, "movie").get("year")
    year = year if isinstance(year, int) else 0
    key = f"{title_key(title)}|{year}" if year else title_key(title)
    return Parsed(title=title, key=key, year=year)


_SEASON_MARK = re.compile(r"(?:^|[\s._-])S\d{1,2}(?:E\d{1,4}|[\s._-]|$)", re.IGNORECASE)


def _before_season(text: str) -> str:
    """The show's name as written before its first season marker — for
    names guessit finds no title in, such as a show called "1883"."""
    match = _SEASON_MARK.search(text)
    return clean_name(text[: match.start()]) if match else ""


def _series(name: str, hint: str) -> Parsed:
    guess = _guess(hint or name, "episode")
    title = str(guess.get("title") or "")
    if not title:
        title = _before_season(hint or name)
        if title.isdigit() and guess.get("year") == int(title):
            # "1923.S01…": the year guessit found is the show's name.
            guess.pop("year", None)
    title = title or clean_name(hint or name)
    # The position comes from the release name: a clean title hint names the
    # show, and seldom the episode.
    position = _guess(name, "episode") if hint else guess
    season, season_to = _int_range(position.get("season"))
    episode, episode_to = _int_range(position.get("episode"))
    year = guess.get("year")
    return Parsed(
        title=title,
        # The show, without its year: "Doctor Who" and "Doctor Who (2005)"
        # releases would otherwise split whenever one name omits the year.
        key=title_key(title),
        year=year if isinstance(year, int) else 0,
        season=season,
        season_to=season_to,
        episode_from=episode,
        episode_to=episode_to,
    )


def _music(name: str, hint: str) -> Parsed:
    text = clean_name(_BRACKETED.sub(" ", _LEADING_TAG.sub("", hint or name)))
    year_match = _YEAR.search(text)
    year = int(year_match.group(1)) if year_match else 0
    # Drop a parenthesised year or format: "(2019)", "(FLAC 24bit)".
    text = re.sub(r"\([^)]*\)", " ", text)
    if " - " in text:
        artist, _, rest = text.partition(" - ")
        album = rest.split(" - ")[0]
    elif text.count("-") >= 2:
        # Scene style: Artist-Album-WEB-FLAC-2019-GROUP.
        artist, album = text.split("-")[:2]
    else:
        return _generic(name, text)
    album = _YEAR.sub(" ", album)
    artist, album = (re.sub(r"\s+", " ", p).strip(" -") for p in (artist, album))
    if not artist or not album:
        return _generic(name, text)
    return Parsed(
        title=f"{artist} – {album}",
        key=f"{title_key(artist)}|{title_key(album)}",
        year=year,
    )


def _book(name: str, hint: str) -> Parsed:
    text = clean_name(_BRACKETED.sub(" ", _LEADING_TAG.sub("", hint or name)))
    parts = [p.strip() for p in text.split(" - ") if p.strip()]
    for index, part in enumerate(parts):
        match = _VOLUME.search(part)
        if match is None:
            continue
        # The series is what comes before the volume: in the part itself
        # ("Asterix T12"), or in the parts before it ("Druuna - Tome 1").
        head = part[: match.start()].strip(" -,")
        series = " - ".join([*parts[:index], head] if head else parts[:index])
        series = _YEAR.sub(" ", series).strip(" -,")
        if not series:
            continue
        low, high = int(match.group(1)), match.group(2)
        return Parsed(
            title=re.sub(r"\s+", " ", series),
            key=title_key(series),
            episode_from=low,
            episode_to=int(high) if high and int(high) != low else None,
        )
    # No volume marker: the title as written, without the uploader's tags.
    return _generic(name, text)


def _generic(name: str, hint: str) -> Parsed:
    title = clean_name(hint or name) or name
    return Parsed(title=title, key=title_key(title) or title.lower())


_BY_KIND = {
    KIND_MOVIE: _movie,
    KIND_SERIES: _series,
    KIND_MUSIC: _music,
    KIND_BOOK: _book,
}


def parse(name: str, kind: str, hint: str = "") -> Parsed:
    """Where a release named ``name`` sits in a subcategory of ``kind``.

    ``hint`` is a cleaner title from elsewhere — an imported catalogue's
    edited title — and is preferred for the title when present. The
    position (season, episode, volume) still comes from the release name.
    """
    parsed = _BY_KIND.get(kind, _generic)(name, hint)
    if parsed.key and parsed.title:
        return parsed
    # A name with nothing usable in it ("...", "[x]"). An empty key would
    # file every such release in a subcategory into one nameless work, so
    # the raw name is the identity: distinct names stay distinct works.
    raw = name.strip()
    return Parsed(
        title=parsed.title or raw or "(untitled)",
        key=parsed.key or f"~{raw.lower()}",
        year=parsed.year,
        season=parsed.season,
        season_to=parsed.season_to,
        episode_from=parsed.episode_from,
        episode_to=parsed.episode_to,
    )


def parse_many(names: Iterable[tuple[str, str]], kind: str) -> list[Parsed]:
    """Parse ``(name, hint)`` pairs. Synchronous and CPU-bound: run it in a
    thread (``asyncio.to_thread``) from async code."""
    return [parse(name, kind, hint) for name, hint in names]


def key_for(kind: str, title: str, year: int = 0) -> str:
    """The key a work's own title and year produce — what a renamed work
    also answers to, so a release parsed to the new title finds it.

    Mirrors how each kind builds its key from a parsed release.
    """
    if kind == KIND_MOVIE:
        return f"{title_key(title)}|{year}" if year else title_key(title)
    if kind == KIND_MUSIC and " – " in title:
        artist, _, album = title.partition(" – ")
        return f"{title_key(artist)}|{title_key(album)}"
    return title_key(title) or f"~{title.strip().lower()}"
