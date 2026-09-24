"""Keeps the library in step with the instances.

Every held torrent has to belong to a release, and a release whose torrents
carry a mapped qBittorrent category is filed without anyone asking. Both
depend only on the database, so this runs even under ``tm serve --no-poll``:
it follows whatever the last poll wrote.
"""

from __future__ import annotations

import asyncio
import contextlib

from tm import logging as tm_logging
from tm.store import Store, SyncReport

__all__ = ["LibrarySync"]

#: Let the first polls land before the first pass, so a fresh start files
#: what the instances hold now rather than what the database held last.
STARTUP_DELAY = 20.0
INTERVAL = 60.0


class LibrarySync:
    """A ``run`` loop plus a ``trigger``, like the other workers."""

    def __init__(self, store: Store, *, interval: float = INTERVAL) -> None:
        self.store = store
        self.interval = interval
        self._log = tm_logging.get("library")
        self._wake = asyncio.Event()

    def trigger(self) -> None:
        """Run a pass now — after a mapping change, say — rather than at the
        next tick."""
        self._wake.set()

    async def once(self) -> SyncReport:
        report = await self.store.sync_held_releases()
        if report.created or report.attached or report.merged or report.placed:
            self._log.info(
                "library synced",
                created=report.created,
                attached=report.attached,
                merged=report.merged,
                backfilled=report.backfilled,
                placed=report.placed,
            )
        return report

    async def run(self) -> None:
        wait = STARTUP_DELAY
        while True:
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._wake.wait(), timeout=wait)
            self._wake.clear()
            wait = self.interval
            try:
                await self.once()
            except asyncio.CancelledError:
                raise
            except Exception as err:
                # A failed pass is retried on the next tick; nothing it does
                # is urgent enough to be worth crashing the service over.
                self._log.error("library sync failed", error=str(err))
