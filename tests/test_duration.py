"""Go-style duration strings.

An operator's existing ``config.yaml`` is full of ``3s`` and ``720h``. If
these stop parsing, the service either refuses to start or — worse — falls
back to defaults and quietly polls at the wrong rate.
"""

from __future__ import annotations

from datetime import timedelta

import pytest

from tm.duration import format_duration, parse_duration


@pytest.mark.parametrize(
    ("text", "seconds"),
    [
        ("0", 0),
        ("0s", 0),
        ("1s", 1),
        ("3s", 3),
        ("15m", 900),
        ("1h", 3600),
        ("720h", 2592000),
        ("17520h", 63072000),
        ("1h30m", 5400),
        ("2h45m30s", 9930),
        ("250ms", 0.25),
        ("1.5h", 5400),
        ("500us", 0.0005),
        ("500µs", 0.0005),
        ("-5s", -5),
        ("+5s", 5),
    ],
)
def test_parse(text: str, seconds: float) -> None:
    assert parse_duration(text).total_seconds() == pytest.approx(seconds)


def test_sub_microsecond_rounds_up_not_to_zero() -> None:
    """timedelta is microsecond-resolution while Go's Duration was
    nanoseconds. Zero is not a smaller duration here, it is a different
    meaning ("no timeout", "disabled"), so a positive value must stay
    positive."""
    assert parse_duration("100ns").total_seconds() == pytest.approx(1e-6)
    assert parse_duration("0ns").total_seconds() == 0


@pytest.mark.parametrize(
    "text",
    ["", "   ", "5", "5x", "abc", "1h30", "s", "1.2.3s", "1h m", "h1"],
)
def test_parse_rejects_nonsense(text: str) -> None:
    """A duration that cannot be parsed must be an error, never a default:
    silently polling every 3 seconds when the file said `3` is worse than
    refusing to start."""
    with pytest.raises(ValueError):
        parse_duration(text)


def test_ms_is_not_read_as_minutes() -> None:
    """The unit table must be matched longest-first, or `250ms` becomes
    250 minutes and the poller hammers every instance."""
    assert parse_duration("250ms").total_seconds() == 0.25
    assert parse_duration("250m").total_seconds() == 15000


@pytest.mark.parametrize(
    ("value", "text"),
    [
        (timedelta(0), "0s"),
        (timedelta(seconds=1), "1s"),
        (timedelta(seconds=3), "3s"),
        (timedelta(minutes=15), "15m"),
        (timedelta(hours=1), "1h"),
        (timedelta(hours=720), "720h"),
        (timedelta(seconds=5400), "1h30m"),
        (timedelta(seconds=90), "1m30s"),
        (timedelta(milliseconds=250), "250ms"),
    ],
)
def test_format(value: timedelta, text: str) -> None:
    assert format_duration(value) == text


@pytest.mark.parametrize(
    "text", ["0s", "1s", "15m", "1h", "720h", "1h30m", "1m30s", "250ms", "17520h"]
)
def test_round_trip(text: str) -> None:
    assert format_duration(parse_duration(text)) == text
