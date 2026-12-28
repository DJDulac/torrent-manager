"""Torrent Manager: one view and one control plane over torrents spread
across several qBittorrent instances and several trackers.

The package layout mirrors the service's responsibilities, and only
``tm.store`` contains SQL: handlers never see a database connection.
"""

from __future__ import annotations

import os
import subprocess
from functools import cache
from pathlib import Path

#: A release's version, stamped from its tag when it is built
#: (tools/stamp_version.py); between releases, this placeholder.
__version__ = "0.0.0"
_PLACEHOLDER = "0.0.0"

__all__ = ["__version__", "build_revision", "version"]


def _git(*args: str) -> str:
    """A git command's output, run in this package's folder; "" if it fails."""
    try:
        out = subprocess.run(
            ["git", *args],
            capture_output=True,
            text=True,
            timeout=2,
            check=False,
            cwd=Path(__file__).resolve().parent,
        )
    except (OSError, subprocess.SubprocessError):
        return ""
    return out.stdout.strip() if out.returncode == 0 else ""


@cache
def version() -> str:
    """The version to show: a release's stamped one, or, in a checkout, the
    last release tag and how far past it — ``0.7.0-3-g1a2b3c4``, with
    ``-dirty`` for uncommitted changes."""
    if __version__ != _PLACEHOLDER:
        return __version__
    described = _git("describe", "--tags", "--match", "v[0-9]*.[0-9]*.[0-9]*", "--dirty")
    return described.removeprefix("v") or __version__


@cache
def build_revision() -> str:
    """Return the git commit this tree was built from, or ``"none"``.

    The Go build stamped this in with ``-ldflags -X``. A wheel has no such
    step, so it is read from git at runtime and cached; an installed copy
    with no repository around it simply reports ``none``, which is what the
    Go build did when ``git`` failed too. A container image has no
    repository either: its build stamps ``TM_BUILD_REVISION`` instead.
    """
    stamped = os.environ.get("TM_BUILD_REVISION", "").strip()
    if stamped:
        return stamped
    return _git("rev-parse", "HEAD") or "none"
