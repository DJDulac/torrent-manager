"""Stamp a release's version into the package, from its tag.

A release is a tag, vMAJOR.MINOR.PATCH, and nothing else: no commit bumps a
version first. CI runs this before building the wheel and the image, so
`tm version` in a release says what it was tagged.

    python -m tools.stamp_version v1.2.3

It refuses a tag of any other shape, and a file whose version line it
cannot find — a release quietly built as the placeholder version would be
worse than none.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

__all__ = ["stamp"]

_TAG = re.compile(r"^v?(\d+\.\d+\.\d+)$")
_FILES = {
    "tm/__init__.py": re.compile(r'^__version__ = "[^"]*"$', re.MULTILINE),
    "pyproject.toml": re.compile(r'^version = "[^"]*"$', re.MULTILINE),
}


def stamp(tag: str, root: Path = Path(".")) -> str:
    """Write the tag's version into the package; the version written."""
    match = _TAG.match(tag.strip())
    if not match:
        raise ValueError(f"{tag!r} is not a release tag: vMAJOR.MINOR.PATCH")
    version = match.group(1)
    for name, line in _FILES.items():
        path = root / name
        text = path.read_text()
        key = "__version__" if name.endswith(".py") else "version"
        stamped, count = line.subn(f'{key} = "{version}"', text, count=1)
        if not count:
            raise ValueError(f"{name}: no version line to stamp")
        path.write_text(stamped)
    return version


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: python -m tools.stamp_version vMAJOR.MINOR.PATCH")
    try:
        print(stamp(sys.argv[1]))
    except ValueError as err:
        sys.exit(str(err))
