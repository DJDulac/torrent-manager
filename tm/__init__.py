"""Torrent Manager: one view and one control plane over torrents spread
across several qBittorrent instances and several trackers.

The package layout mirrors the service's responsibilities, and only
``tm.store`` contains SQL: handlers never see a database connection.
"""

from __future__ import annotations

import subprocess
from functools import cache

__version__ = "0.1.0"

__all__ = ["__version__", "build_revision"]


@cache
def build_revision() -> str:
    """Return the git commit this tree was built from, or ``"none"``.

    The Go build stamped this in with ``-ldflags -X``. A wheel has no such
    step, so it is read from git at runtime and cached; an installed copy
    with no repository around it simply reports ``none``, which is what the
    Go build did when ``git`` failed too.
    """
    try:
        out = subprocess.run(
            ["git", "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            timeout=2,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return "none"
    return out.stdout.strip() if out.returncode == 0 else "none"
