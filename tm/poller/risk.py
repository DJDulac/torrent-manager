"""Recomputing tracker risk.

It runs hourly as well as on demand, because time passing alone can change
the answer: a window expires while nothing about the torrent moved.
"""

from __future__ import annotations

import asyncio
import contextlib
import time

from tm import logging as tm_logging
from tm import metrics, policy
from tm.models import RISK_AT_RISK, RISK_BREACHED, RISK_NONE, Policy, Torrent, active
from tm.sse import EVENT_TRACKER, Hub
from tm.store import RiskUpdate, Store

__all__ = ["RiskRunner"]

#: How long after startup the first pass runs, once instances have had a
#: chance to report something worth evaluating.
FIRST_PASS_DELAY = 30.0
INTERVAL = 3600.0
#: The window the upload-rate projection extrapolates from.
RATE_WINDOW = 6 * 3600


def needs_projection(torrent: Torrent, p: Policy, now: int) -> bool:
    """Whether a torrent is close enough to its deadline that the
    extrapolated upload rate could change the verdict.

    The projection costs a query per torrent, so it is only fetched where it
    can actually matter.
    """
    if p.hnr_window is None or p.min_ratio is None or torrent.added_on == 0:
        return False
    if not active(torrent.state):
        return False  # an inactive torrent is at risk regardless of rate
    window = float(p.hnr_window)
    if window <= 0:
        return False
    remaining = float(torrent.added_on + p.hnr_window - now)
    return remaining > 0 and remaining / window < policy.AT_RISK_FRACTION


class RiskRunner:
    def __init__(self, store: Store, hub: Hub) -> None:
        self.store = store
        self.hub = hub
        self._log = tm_logging.get("risk")
        self._wake = asyncio.Event()

    def trigger(self) -> None:
        """Ask for a pass now, after a policy or attribution change."""
        self._wake.set()

    async def run(self) -> None:
        wait = FIRST_PASS_DELAY
        while True:
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._wake.wait(), timeout=wait)
            self._wake.clear()
            try:
                await self.once()
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.error("risk pass failed", error=str(err))
            wait = INTERVAL

    async def once(self) -> None:
        started = time.perf_counter()
        candidates, policies = await self.store.policy_candidates()
        if not candidates:
            await self._update_tracker_gauges()
            return

        now = int(time.time())
        updates: list[RiskUpdate] = []
        for torrent in candidates:
            if torrent.tracker is None:
                continue
            p = policies.get(torrent.tracker.slug)
            if p is None:
                continue
            inputs = policy.Inputs(now=now)
            if needs_projection(torrent, p, now):
                rate = 0.0
                with contextlib.suppress(Exception):
                    rate = await self.store.recent_upload_rate(torrent.ref, RATE_WINDOW)
                inputs = policy.Inputs(now=now, upload_rate=rate)
            verdict = policy.evaluate(torrent, p, inputs)
            updates.append(RiskUpdate(ref=torrent.ref, risk=verdict.risk, reason=verdict.reason))

        changed = await self.store.apply_risk(updates)
        self._log.debug(
            "risk pass complete",
            evaluated=len(updates),
            changed=changed,
            duration_ms=int((time.perf_counter() - started) * 1000),
        )
        if changed:
            self.hub.publish(EVENT_TRACKER, self.store.revision, {"risk_updated": changed})
        await self._update_tracker_gauges()

    async def _update_tracker_gauges(self) -> None:
        try:
            trackers = await self.store.list_trackers()
        except Exception as err:
            self._log.error("listing trackers for metrics", error=str(err))
            return
        for tracker in trackers:
            metrics.torrents_by_tracker.labels(tracker=tracker.slug, risk=RISK_AT_RISK).set(
                tracker.at_risk
            )
            metrics.torrents_by_tracker.labels(tracker=tracker.slug, risk=RISK_BREACHED).set(
                tracker.breached
            )
            other = max(0, tracker.torrents - tracker.at_risk - tracker.breached)
            metrics.torrents_by_tracker.labels(tracker=tracker.slug, risk=RISK_NONE).set(other)
