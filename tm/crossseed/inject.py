"""Adding a matched release to the instance that holds its data, and the
recheck that decides whether it may start.

The rule everything here keeps: **nothing is started that could download
what is already held.** A proven match with the held paths is byte-identical
and starts at once, unchecked. Anything else is added stopped, pointed at
the held files, rechecked, and started only when the check finds what it
should — all of it for an exact match. One that falls short is removed from
qBittorrent, its data left alone: removal never deletes files.
"""

from __future__ import annotations

import asyncio
import time
from collections.abc import Awaitable, Callable
from typing import Any

from tm.models import (
    MATCH_CHECKING,
    MATCH_FAILED,
    MATCH_PARTIAL,
    MATCH_PROVEN,
    MATCH_SEEDING,
    CrossSeedMatch,
    CrossSeedSettings,
)
from tm.qbit import AddOptions, Client, NamedFile
from tm.torrentfile import parse_meta

__all__ = ["CHECKING", "GRACE", "Outcome", "check", "inject", "labels"]

#: States in which qBittorrent is still checking, or about to.
CHECKING = frozenset(
    {"checkingUP", "checkingDL", "checkingResumeData", "allocating", "metaDL", "moving"}
)
#: How long a torrent that never showed a checking state is given before
#: its progress is believed: the recheck may not have begun when it is
#: first looked at.
GRACE = 120

Sleep = Callable[[float], Awaitable[None]]


class Outcome:
    """Where a match went, and why."""

    def __init__(self, state: str, error: str = "", evidence: dict[str, Any] | None = None):
        self.state, self.error, self.evidence = state, error, evidence


def labels(settings: CrossSeedSettings) -> tuple[str, list[str]]:
    """(category, tags) for what is added, as Settings say."""
    category = settings.category if settings.label in ("category", "both") else ""
    tags = [settings.tag] if settings.label in ("tag", "both") else []
    return category, tags


async def _appear(client: Client, infohash: str, sleep: Sleep) -> bool:
    """Wait for an added torrent to be listed: qBittorrent adds in the
    background, and a rename before then finds nothing to rename."""
    for _ in range(20):
        if await client.info([infohash]):
            return True
        await sleep(0.5)
    return False


async def inject(
    client: Client,
    match: CrossSeedMatch,
    data: bytes,
    settings: CrossSeedSettings,
    *,
    sleep: Sleep = asyncio.sleep,
    linked: bool = False,
) -> Outcome:
    """Add ``match``'s release where the held data is — or, ``linked``,
    where its hardlinks are."""
    meta = parse_meta(data)
    if await client.info([meta.infohash]):
        return Outcome(MATCH_FAILED, "it is already on the instance")
    if match.kind == MATCH_PARTIAL and not linked:
        # It downloads what is missing: never into the held data's folder.
        return Outcome(MATCH_FAILED, "a partial match is added through hardlinks over SSH")

    category, tags = labels(settings)
    if category:
        await client.ensure_category(category)
    direct = match.kind == MATCH_PROVEN and not match.renamed
    await client.add(
        AddOptions(
            files=[NamedFile(name=f"{meta.infohash[:8]}.torrent", data=data)],
            save_path=match.save_path,
            category=category,
            tags=tags,
            # Byte-identical at the same paths: nothing to check.
            paused=not direct,
            skip_checking=direct,
            # The save path is the held data's, whatever the category says.
            auto_tmm=False,
            content_layout="Original",
        )
    )
    if direct:
        return Outcome(MATCH_SEEDING)
    if not await _appear(client, meta.infohash, sleep):
        return Outcome(MATCH_FAILED, "qBittorrent did not list it after adding it")
    for release_path, held_path in match.evidence.get("mapping", []):
        if release_path != held_path:
            await client.rename_file(meta.infohash, release_path, held_path)
    await client.recheck([meta.infohash])
    return Outcome(MATCH_CHECKING)


def required(match: CrossSeedMatch) -> float:
    """The progress a recheck must reach: all of it, unless files are
    missing — then what is held, less the pieces that straddle a missing
    file and so cannot pass."""
    if match.kind != MATCH_PARTIAL:
        return 1.0
    evidence = match.evidence
    total = int(evidence.get("total_bytes") or 0)
    if not total:
        return 1.0
    straddling = 2 * len(evidence.get("missing", [])) * int(evidence.get("piece_length") or 0)
    return max(0.0, (int(evidence.get("matched_bytes") or 0) - straddling) / total)


async def check(client: Client, match: CrossSeedMatch, checking_at: int) -> Outcome | None:
    """Look at a rechecking match: None while it is still at it; seeding
    once started; failed, and removed without its data, when it fell short."""
    found = await client.info([match.infohash])
    if not found:
        return Outcome(MATCH_FAILED, "it is no longer on the instance")
    torrent = found[0]
    state = str(torrent.get("state") or "")
    evidence = dict(match.evidence)
    if state in CHECKING:
        if not evidence.get("seen_checking"):
            evidence["seen_checking"] = True
            return Outcome(MATCH_CHECKING, evidence=evidence)
        return None
    progress = float(torrent.get("progress") or 0)
    need = required(match)
    if progress >= need - 1e-9:
        await client.start([match.infohash])
        evidence["checked_progress"] = progress
        return Outcome(MATCH_SEEDING, evidence=evidence)
    if not evidence.get("seen_checking") and time.time() - checking_at < GRACE:
        return None
    # Never with its files: they are the held data.
    await client.delete([match.infohash], delete_files=False)
    evidence["checked_progress"] = progress
    return Outcome(
        MATCH_FAILED,
        f"the recheck found {progress:.1%} of it, not {need:.1%}: removed, data untouched",
        evidence,
    )
