"""Where a qBittorrent path is on the SSH host.

qBittorrent often runs in a container: what it calls /downloads is
/mnt/pool/downloads on the host tm reaches over SSH. Each mapping is one
line, ``qBittorrent path => host path``; the longest prefix that matches
wins, and a path no mapping covers is an error rather than a guess.
"""

from __future__ import annotations

import posixpath
from dataclasses import dataclass

__all__ = ["PathMap", "clean_lines", "join"]


def clean_lines(text: str) -> str:
    """Lines trimmed, blank ones dropped."""
    return "\n".join(line.strip() for line in text.splitlines() if line.strip())


def join(*parts: str) -> str:
    """A '/'-separated path, normalised; never escaping its first part."""
    head = parts[0].rstrip("/") or "/"
    rest = posixpath.normpath("/".join(p.strip("/") for p in parts[1:] if p))
    if rest in (".", ""):
        return head
    if rest.startswith("..") or rest.startswith("/"):
        raise ValueError(f"{'/'.join(parts[1:])!r} leaves {head}")
    return posixpath.join(head, rest)


def _absolute(path: str) -> str:
    if not path.startswith("/"):
        raise ValueError(f"{path!r} is not an absolute path")
    clean = posixpath.normpath(path)
    return "/" if clean == "/" else clean.rstrip("/")


def _under(path: str, prefix: str) -> bool:
    return prefix == "/" or path == prefix or path.startswith(prefix + "/")


@dataclass(frozen=True, slots=True)
class PathMap:
    """(qBittorrent prefix, host prefix) pairs, the longest first."""

    pairs: tuple[tuple[str, str], ...] = ()

    @classmethod
    def parse(cls, text: str) -> PathMap:
        """``qbit => host`` per line; a line with no arrow maps a path to
        itself — qBittorrent and SSH see the same filesystem."""
        pairs = []
        for number, line in enumerate(clean_lines(text).splitlines(), 1):
            qbit, arrow, host = line.partition("=>")
            if not arrow:
                host = qbit
            try:
                pairs.append((_absolute(qbit.strip()), _absolute(host.strip())))
            except ValueError as err:
                raise ValueError(f"mapping line {number}: {err}") from err
        pairs.sort(key=lambda p: -len(p[0]))
        return cls(tuple(pairs))

    def to_host(self, path: str) -> str:
        path = _absolute(path)
        for qbit, host in self.pairs:
            if _under(path, qbit):
                tail = path[len(qbit) :].lstrip("/") if qbit != "/" else path.lstrip("/")
                return join(host, tail) if tail else host
        raise ValueError(f"no mapping covers {path}: add a line 'qBittorrent path => host path'")
