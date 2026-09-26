"""Reading every configured tracker account once a day, and on demand."""

from __future__ import annotations

import asyncio
import contextlib

import httpx

from tm import logging as tm_logging
from tm.models import AUTH_PASSWORD, TrackerStats
from tm.sites import LOGIN_DELAY, SiteError, Trace, read_stats
from tm.sse import EVENT_TRACKER, Hub
from tm.store import Store
from tm.store.base import now

__all__ = ["EVERY", "SiteStats"]

#: How often each account is read.
EVERY = 24 * 3600
#: How often the worker looks for accounts due.
CHECK = 15 * 60
STARTUP_DELAY = 60.0


class SiteStats:
    """A ``run`` loop plus ``refresh`` for the "Refresh now" button."""

    def __init__(
        self,
        store: Store,
        hub: Hub | None = None,
        *,
        transport: httpx.AsyncBaseTransport | None = None,
        login_delay: float = LOGIN_DELAY,
    ) -> None:
        self.store = store
        self.hub = hub
        self.transport = transport
        self.login_delay = login_delay
        self._log = tm_logging.get("sites")
        self._wake = asyncio.Event()
        # One login at a time per tracker: the button and the daily pass
        # must not both log in with the same session.
        self._locks: dict[int, asyncio.Lock] = {}

    def trigger(self) -> None:
        self._wake.set()

    async def run(self) -> None:
        wait = STARTUP_DELAY
        while True:
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._wake.wait(), timeout=wait)
            self._wake.clear()
            wait = CHECK
            try:
                await self.once()
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.error("site stats pass failed", error=str(err))

    async def once(self) -> int:
        """Read every account due; how many were tried."""
        due = await self.store.accounts_due(now() - EVERY)
        for tracker_id in due:
            with contextlib.suppress(SiteError):
                await self.refresh(tracker_id)
        return len(due)

    async def refresh(self, tracker_id: int, *, trace: Trace | None = None) -> TrackerStats:
        """Log in, read and record. A failure is recorded against the
        account and raised as :class:`SiteError`. ``trace`` collects every
        response, for a look at what the site answered."""
        lock = self._locks.setdefault(tracker_id, asyncio.Lock())
        async with lock:
            account = await self.store.get_tracker_account(tracker_id, open_secrets=True)
            try:
                if account.undecryptable:
                    raise SiteError(
                        "the stored credential cannot be decrypted: enter it again", "auth"
                    )
                reading = await read_stats(
                    account,
                    transport=self.transport,
                    login_delay=self.login_delay,
                    trace=trace,
                    identity=await self.store.site_identity(),
                )
            except SiteError as err:
                self._log.warning(
                    "site stats failed", tracker=tracker_id, reason=err.reason, error=str(err)
                )
                await self.store.record_site_failure(tracker_id, str(err))
                if err.reason == "auth" and account.auth == AUTH_PASSWORD:
                    # A dead session is not worth keeping.
                    await self.store.save_site_session(tracker_id, {})
                self._publish()
                raise
            if reading.session is not None:
                await self.store.save_site_session(tracker_id, reading.session)
            stats = await self.store.record_site_stats(tracker_id, reading.stats)
            self._log.info("site stats read", tracker=tracker_id, ratio=stats.ratio)
            self._publish()
            return stats

    def _publish(self) -> None:
        if self.hub is not None:
            self.hub.publish(EVENT_TRACKER, self.store.revision, {"site_stats": True})
