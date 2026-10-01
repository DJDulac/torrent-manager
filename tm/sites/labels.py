"""Figures written as text: a label, then — a colon, a cell boundary, a
few spaces later — its value. "Uploaded: 1.2 GB", "Envoyé | 1,5 To",
"Ratio 0.85".

The XBTIT reader looks for the labels it knows; a recipe names its own; the
workbench lists every label/value pair on a page for you to pick from. All
three read the same way, from :func:`tm.sites.html.page_text`.
"""

from __future__ import annotations

import re
from dataclasses import dataclass

from tm.models import FIGURES
from tm.sites import parse_number, parse_size

__all__ = [
    "FIGURES",
    "KNOWN",
    "Candidate",
    "candidates",
    "parse_value",
    "value_after",
]


# The labels trackers mostly use, in English, French and Italian.
KNOWN = {
    "uploaded": r"uploaded|upload|ul|envoy[ée]s?|upload[ée]s?|partag[ée]s?|caricat[oi]|inviat[oi]",
    "downloaded": r"downloaded|download|dl|t[ée]l[ée]charg[ée]s?|re[çc]us?|scaricat[oi]",
    "ratio": r"share ratio|ratio|rapporto",
    "required_ratio": r"required ratio|min(?:imum)? ratio|ratio (?:requis|minimum|richiesto)",
    "buffer": r"buffer",
    "bonus": r"seed ?bonus|bonus points?|points? (?:de )?bonus|bonus|seedbonus|bon",
    "seeding": r"seeding|en seed|in seed|seeds?",
    "leeching": r"leeching|en leech|in leech|leechs?",
    "hit_and_runs": r"hit ?(?:and|&|&amp;) ?runs?|h&r|hnr",
}

#: Between a label and its value: a colon, the cell boundary, spaces.
GAP = r"[\s|:=]{0,12}"
_VALUES = {
    "size": r"(\d[\d.,\s ]*\s*(?:[kmgtpe]?i?[bo]|bytes?|octets?))(?![a-z])",
    "number": r"(\d[\d.,\s ]*\d|\d)",
    "count": r"(\d[\d.,\s ]*\d|\d)",
    "ratio": r"(\d+(?:[.,]\d+)?|∞|inf\w*)",
}
# A site-wide figure — the tracker's statistics block — is never yours.
_SITE_WIDE = re.compile(r"(?:total|totale?s?|tracker|site)\W*$", re.IGNORECASE)


def value_after(text: str, label: str, kind: str, *, literal: bool = False) -> str | None:
    """The text of the first value of ``kind`` that follows ``label`` in a
    page's text, skipping site-wide totals. ``label`` is a regex, or plain
    text when ``literal``."""
    pattern = re.escape(label.strip()) if literal else label
    compiled = re.compile(rf"(?<![\w-])(?:{pattern})(?![\w-]){GAP}{_VALUES[kind]}", re.IGNORECASE)
    for match in compiled.finditer(text):
        if _SITE_WIDE.search(text[max(0, match.start() - 12) : match.start()]):
            continue
        return match.group(1).strip()
    return None


def parse_value(kind: str, text: str | None) -> float | int | None:
    """A matched value as a number: bytes for a size, None for an infinite
    ratio or anything unreadable."""
    if not text:
        return None
    if kind == "size":
        return parse_size(text)
    if kind == "ratio" and not text[0].isdigit():
        return None
    number = parse_number(text)
    if number is None:
        return None
    return int(number) if kind == "count" else number


@dataclass(slots=True)
class Candidate:
    """A label and the value after it, as a page shows them."""

    label: str
    value: str
    kind: str
    #: The figure it most likely is, or ''.
    guess: str = ""

    def as_json(self) -> dict[str, str]:
        return {"label": self.label, "value": self.value, "kind": self.kind, "guess": self.guess}


_LABEL_TEXT = re.compile(r"^[^\d|]{1,30}?$")


def _kind_of(value: str) -> str | None:
    value = value.strip()
    if re.fullmatch(_VALUES["size"], value, re.IGNORECASE):
        return "size"
    if re.fullmatch(r"\d+[.,]\d+|∞|inf\w*", value, re.IGNORECASE):
        return "ratio"
    if re.fullmatch(_VALUES["number"], value):
        return "number"
    return None


def _guess(label: str) -> str:
    for figure, pattern in KNOWN.items():
        if re.fullmatch(rf"(?:{pattern})\W*", label, re.IGNORECASE):
            return figure
    for figure, pattern in KNOWN.items():
        if re.search(rf"(?<![\w-])(?:{pattern})(?![\w-])", label, re.IGNORECASE):
            return figure
    return ""


def candidates(text: str) -> list[Candidate]:
    """Every "label: value" pair on a page's text: a short label, then a
    size, a number or a ratio — in the same cell after a colon, or alone in
    the next cell. Site-wide totals are left out."""
    cells = [c.strip() for c in text.split(" | ")]
    out: list[Candidate] = []
    seen: set[tuple[str, str]] = set()

    def add(label: str, value: str) -> None:
        label = label.strip().rstrip(":").strip()
        kind = _kind_of(value)
        if not kind or not label or not _LABEL_TEXT.match(label) or _SITE_WIDE.search(label):
            return
        if re.match(r"total\b|totale?s?\b", label, re.IGNORECASE):
            return
        key = (label.lower(), value.strip())
        if key in seen:
            return
        seen.add(key)
        out.append(Candidate(label=label, value=value.strip(), kind=kind, guess=_guess(label)))

    for i, cell in enumerate(cells):
        if ":" in cell:
            label, _, value = cell.rpartition(":")
            if value.strip():
                add(label, value)
                continue
        if i + 1 < len(cells) and not _kind_of(cell):
            add(cell, cells[i + 1])
    return out
