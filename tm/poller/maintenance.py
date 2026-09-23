"""Folding rollups hourly and pruning once a day.

Both are cheap and boring, which is the point: retention that needs
attention does not get run.
"""

from __future__ import annotations

import asyncio
import time
from datetime import datetime

from tm import logging as tm_logging
from tm import metrics
from tm.config import Database as DatabaseConfig
from tm.store import Store

__all__ = ["Maintenance"]

HOURLY = 3600.0
#: How often the clock is checked for the prune window. Ten minutes is fine
#: for an hour-granular schedule and costs nothing.
CHECK_INTERVAL = 600.0
#: Minimum gap between prunes, so a long maintenance hour cannot run it
#: twice.
PRUNE_COOLDOWN = 12 * 3600.0


class Maintenance:
    def __init__(self, store: Store, cfg: DatabaseConfig) -> None:
        self.store = store
        self.cfg = cfg
        self._log = tm_logging.get("maintenance")

    async def run(self) -> None:
        await self._rollup()
        await self._report_size()

        last_rollup = time.monotonic()
        last_prune = 0.0
        while True:
            await asyncio.sleep(CHECK_INTERVAL)
            now = time.monotonic()
            if now - last_rollup >= HOURLY:
                last_rollup = now
                await self._rollup()
                await self._report_size()
            # The prune runs at a configured *local* hour, so an operator can
            # put it somewhere their disks are idle.
            if datetime.now().hour == self.cfg.maintenance_hour and (
                last_prune == 0.0 or now - last_prune > PRUNE_COOLDOWN
            ):
                last_prune = now
                await self._prune()

    async def _rollup(self) -> None:
        try:
            await self.store.write_rollups()
        except asyncio.CancelledError:
            raise
        except Exception as err:
            self._log.error("writing rollups", error=str(err))

    async def _prune(self) -> None:
        started = time.perf_counter()
        try:
            pruned = await self.store.prune(
                retain_samples=int(self.cfg.retain_samples.total_seconds()),
                retain_rollups=int(self.cfg.retain_rollups.total_seconds()),
                retain_audit=int(self.cfg.retain_audit.total_seconds()),
            )
        except asyncio.CancelledError:
            raise
        except Exception as err:
            self._log.error("pruning", error=str(err))
            return

        total = 0
        for table, count in pruned.items():
            metrics.maintenance_pruned.labels(table=table).inc(count)
            total += count
        metrics.maintenance_last_run.set(time.time())
        self._log.info(
            "maintenance complete",
            rows=total,
            duration_ms=int((time.perf_counter() - started) * 1000),
        )
        await self._report_size()

    async def _report_size(self) -> None:
        try:
            metrics.db_size.set(await self.store.database_size())
        except Exception as err:
            self._log.debug("reading database size", error=str(err))
