"""Reading every configured tracker account once a day, and on demand."""

from __future__ import annotations

import asyncio
import contextlib
import secrets
import time
from collections.abc import AsyncIterator
from dataclasses import dataclass

import httpx

from tm import logging as tm_logging
from tm.models import AUTH_PASSWORD, ENGINE_UNIT3D, SiteIdentity, TrackerAccount, TrackerStats
from tm.sites import LOGIN_DELAY, Reading, SiteError, Trace, read_stats, unit3d
from tm.sites.flaresolverr import FlareSolverr
from tm.sites.workbench import Workbench
from tm.sse import EVENT_TRACKER, Hub
from tm.store import NotFoundError, Store
from tm.store.base import now
from tm.torrentfile.bencode import BencodeError
from tm.torrentfile.meta import parse_meta

__all__ = ["DOWNLOADABLE", "EVERY", "Fetched", "SiteStats"]

#: The engines a .torrent can be downloaded from, by id.
DOWNLOADABLE = (ENGINE_UNIT3D,)
#: How long a looked-up .torrent waits for its Add; then look it up again.
FETCHED_TTL = 15 * 60


@dataclass(slots=True)
class Fetched:
    """A .torrent downloaded from a site and held for its Add. The bytes
    stay here: its announce URL carries your passkey."""

    token: str
    tracker_id: int
    torrent_id: int
    infohash: str
    name: str
    size: int
    files: int
    private: bool
    data: bytes = b""
    at: float = 0.0

    def as_json(self) -> dict[str, object]:
        return {
            "token": self.token,
            "torrent_id": self.torrent_id,
            "infohash": self.infohash,
            "name": self.name,
            "size": self.size,
            "files": self.files,
            "private": self.private,
        }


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
        self._fetched: dict[str, Fetched] = {}
        self.workbench = Workbench(self)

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
                reading = await self._read(account, trace)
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

    async def fetch_torrent(self, tracker_id: int, text: str) -> Fetched:
        """Download a torrent by its id on the site — or its address — and
        hold it for :meth:`take`."""
        lock = self._locks.setdefault(tracker_id, asyncio.Lock())
        async with lock:
            account = await self.store.get_tracker_account(tracker_id, open_secrets=True)
            if account.engine not in DOWNLOADABLE:
                raise SiteError(
                    f"downloading from {account.engine} sites is not supported yet", "parse"
                )
            if account.via_flaresolverr:
                raise SiteError(
                    "this tracker goes through FlareSolverr, which fetches pages, not files: "
                    "a .torrent cannot come through it",
                    "parse",
                )
            if account.undecryptable:
                raise SiteError("the stored credential cannot be decrypted: enter it again", "auth")
            number = unit3d.torrent_id(text)
            try:
                data, session = await unit3d.download(
                    account,
                    number,
                    transport=self.transport,
                    login_delay=self.login_delay,
                    identity=await self.store.identity_for(account),
                )
            except httpx.HTTPError as err:
                raise SiteError(f"cannot reach {account.base_url}: {err}", "network") from err
            except SiteError as err:
                if err.reason == "auth" and account.auth == AUTH_PASSWORD:
                    await self.store.save_site_session(tracker_id, {})
                raise
            if session is not None:
                await self.store.save_site_session(tracker_id, session)
        try:
            meta = parse_meta(data)
        except BencodeError as err:
            raise SiteError(f"the site's file is not a .torrent: {err}", "parse") from err
        self._prune()
        fetched = Fetched(
            token=secrets.token_urlsafe(18),
            tracker_id=tracker_id,
            torrent_id=number,
            infohash=meta.infohash,
            name=meta.name,
            size=meta.total_length,
            files=len(meta.content_files),
            private=meta.private,
            data=data,
            at=time.monotonic(),
        )
        self._fetched[fetched.token] = fetched
        self._log.info("torrent fetched", tracker=tracker_id, torrent=number)
        return fetched

    @contextlib.asynccontextmanager
    async def route(
        self, account: TrackerAccount
    ) -> AsyncIterator[tuple[httpx.AsyncBaseTransport | None, SiteIdentity | None]]:
        """(transport, identity) to reach the account's site with: directly,
        as the browser identity, or through FlareSolverr's browser — which
        is its own identity — for a site behind a bot check."""
        if not account.via_flaresolverr:
            yield self.transport, await self.store.identity_for(account)
            return
        url = await self.store.flaresolverr_url()
        if not url:
            raise SiteError(
                "this tracker goes through FlareSolverr, but its address is not set: "
                "Settings → Trackers → FlareSolverr",
                "parse",
            )
        async with FlareSolverr(url, transport=self.transport) as solved:
            yield solved, None

    async def _read(self, account: TrackerAccount, trace: Trace | None) -> Reading:
        """Read the account's site, by the way :meth:`route` gives."""
        async with self.route(account) as (transport, identity):
            return await read_stats(
                account,
                transport=transport,
                login_delay=self.login_delay,
                trace=trace,
                identity=identity,
            )

    def take(self, token: str, tracker_id: int) -> Fetched:
        """The torrent a look-up held, once: an Add uses it up."""
        self._prune()
        fetched = self._fetched.get(token)
        if fetched is None or fetched.tracker_id != tracker_id:
            raise NotFoundError("that look-up has expired: look the torrent up again")
        del self._fetched[token]
        return fetched

    def _prune(self) -> None:
        cutoff = time.monotonic() - FETCHED_TTL
        for token in [t for t, f in self._fetched.items() if f.at < cutoff]:
            del self._fetched[token]
        # A handful at most is ever waiting; this bounds a flood.
        while len(self._fetched) > 32:
            del self._fetched[next(iter(self._fetched))]

    def _publish(self) -> None:
        if self.hub is not None:
            self.hub.publish(EVENT_TRACKER, self.store.revision, {"site_stats": True})
