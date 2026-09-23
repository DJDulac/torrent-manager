"""Go-style duration strings, so existing ``config.yaml`` files keep working.

The Go build wrote durations with ``time.Duration``, which YAML-encodes as
``3s``, ``720h``, ``1h30m``. Pydantic understands ISO 8601 and bare seconds
but not that spelling, so an operator's existing file would silently fail to
load. This module is the compatibility layer, and it is deliberately strict:
a value it cannot parse is an error, never a default.
"""

from __future__ import annotations

import re
from datetime import timedelta
from typing import Annotated, Any

from pydantic import BeforeValidator, PlainSerializer

_UNITS = {
    "ns": 1e-9,
    "us": 1e-6,
    "µs": 1e-6,  # Go emits U+00B5 MICRO SIGN
    "μs": 1e-6,  # and some editors rewrite it to GREEK SMALL LETTER MU
    "ms": 1e-3,
    "s": 1.0,
    "m": 60.0,
    "h": 3600.0,
}

# Ordered longest-first so "ms" is not read as "m" followed by a stray "s".
_TERM = re.compile(r"(\d+(?:\.\d+)?)(ns|us|µs|μs|ms|s|m|h)")


def parse_duration(text: str) -> timedelta:
    """Parse a Go duration string such as ``1h30m`` or ``250ms``."""
    raw = text.strip()
    if not raw:
        raise ValueError("empty duration")
    if raw in ("0", "-0"):
        return timedelta(0)

    negative = raw.startswith("-")
    if raw[0] in "+-":
        raw = raw[1:]

    seconds, position = 0.0, 0
    for match in _TERM.finditer(raw):
        if match.start() != position:
            break
        seconds += float(match.group(1)) * _UNITS[match.group(2)]
        position = match.end()
    if position != len(raw) or position == 0:
        raise ValueError(f"invalid duration {text!r}: expected a form like 3s, 15m or 1h30m")

    # Go's Duration is nanoseconds; Python's timedelta is microseconds. A
    # sub-microsecond value would round to zero, and zero is not a smaller
    # duration here — it is a different meaning ("no timeout", "disabled").
    # Round a positive value up to the smallest representable one instead,
    # so precision is lost but intent is not.
    if 0 < seconds < 1e-6:
        seconds = 1e-6
    return timedelta(seconds=-seconds if negative else seconds)


def format_duration(value: timedelta) -> str:
    """Render a timedelta the way Go's ``Duration.String`` would.

    Round-tripping matters: ``tm config init`` writes a starter file that a
    Go-era operator should still recognise, and the config tests compare
    emitted text rather than floats.
    """
    total = value.total_seconds()
    if total == 0:
        return "0s"
    sign, total = ("-", -total) if total < 0 else ("", total)

    if total < 1:
        for unit, scale in (("ms", 1e-3), ("us", 1e-6), ("ns", 1e-9)):
            if total >= scale:
                return f"{sign}{_trim(total / scale)}{unit}"
        return f"{sign}{_trim(total / 1e-9)}ns"

    hours, rest = divmod(total, 3600)
    minutes, secs = divmod(rest, 60)
    out = sign
    if hours:
        out += f"{int(hours)}h"
    if minutes or (hours and secs):
        out += f"{int(minutes)}m"
    if secs or not (hours or minutes):
        out += f"{_trim(secs)}s"
    return out


def _trim(value: float) -> str:
    return f"{value:.9f}".rstrip("0").rstrip(".") or "0"


def _validate(value: Any) -> Any:
    if isinstance(value, str):
        return parse_duration(value)
    if isinstance(value, int | float) and not isinstance(value, bool):
        # A bare number means seconds, matching how YAML users usually
        # reach for it and how the env-var overrides accept both spellings.
        return timedelta(seconds=value)
    return value


# The annotated type used throughout the config models.
Duration = Annotated[
    timedelta,
    BeforeValidator(_validate),
    PlainSerializer(format_duration, return_type=str),
]
