"""Rendering CLI results.

Data always goes to stdout; diagnostics go to stderr. That is what makes
``tm torrent list -o json | jq`` work with any log level set.
"""

from __future__ import annotations

import csv
import json
import sys
import time
from typing import Any

import typer

__all__ = [
    "format_ago",
    "format_bytes",
    "format_duration",
    "format_time",
    "render",
    "short_hash",
    "truncate",
]

BYTE_UNITS = ("B", "KiB", "MiB", "GiB", "TiB", "PiB")


def render(fmt: str, headers: list[str], rows: list[list[str]], raw: Any = None) -> None:
    """Write a result in the format selected by ``--output``."""
    if fmt == "json":
        json.dump(raw, sys.stdout, indent=2, default=str)
        sys.stdout.write("\n")
        return
    if fmt == "csv":
        writer = csv.writer(sys.stdout)
        writer.writerow(headers)
        writer.writerows(rows)
        return
    _table(headers, rows)


def _table(headers: list[str], rows: list[list[str]]) -> None:
    if not rows:
        typer.echo("(no rows)")
        return
    widths = [len(h) for h in headers]
    for row in rows:
        for index, cell in enumerate(row):
            widths[index] = max(widths[index], len(cell))
    line = "  ".join(h.ljust(widths[i]) for i, h in enumerate(headers))
    typer.echo(line.rstrip())
    for row in rows:
        typer.echo("  ".join(c.ljust(widths[i]) for i, c in enumerate(row)).rstrip())


def truncate(value: str, limit: int) -> str:
    """Shorten a value so a table stays readable in a terminal."""
    if limit <= 1 or len(value) <= limit:
        return value
    return value[: limit - 1] + "…"


def short_hash(value: str) -> str:
    """The first eight characters of an infohash — enough to recognise and
    short enough to scan."""
    return value[:8]


def format_time(timestamp: int) -> str:
    if not timestamp:
        return "never"
    return time.strftime("%Y-%m-%d %H:%M", time.localtime(timestamp))


def format_ago(timestamp: int) -> str:
    if not timestamp:
        return "never"
    return format_duration(int(time.time()) - timestamp) + " ago"


def format_duration(seconds: int) -> str:
    seconds = abs(int(seconds))
    if seconds < 60:
        return f"{seconds}s"
    if seconds < 3600:
        return f"{seconds // 60}m"
    if seconds < 86400:
        return f"{seconds // 3600}h{(seconds % 3600) // 60}m"
    return f"{seconds // 86400}d{(seconds % 86400) // 3600}h"


def format_bytes(n: int) -> str:
    if n <= 0:
        return "0 B"
    value = float(n)
    index = 0
    while value >= 1024 and index < len(BYTE_UNITS) - 1:
        value /= 1024
        index += 1
    if index == 0:
        return f"{n} B"
    return f"{value:.1f} {BYTE_UNITS[index]}"
