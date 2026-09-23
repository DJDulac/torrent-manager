"""The background scan that works out content identity.

The work is one ``torrents/export`` per infohash, which is why it is bounded
and pausable rather than eager: on a large pool it is hours of traffic, and
none of it is urgent. Bandwidth is the real cost, not CPU — an export
carries the whole pieces blob, about 80 KB for a 64 GiB torrent at 16 MiB
pieces.
"""

from __future__ import annotations

import asyncio
import contextlib
import time

from tm import logging as tm_logging
from tm import metrics
from tm.config import Content as ContentConfig
from tm.content.keys import keys_from
from tm.models import CONTENT_OK, CONTENT_RETRY, CONTENT_UNSUPPORTED, Content
from tm.qbit import Config as QbitConfig
from tm.qbit import Pool
from tm.sse import EVENT_CONTENT, Hub
from tm.store import NotFoundError, ScanCandidate, Store
from tm.torrentfile import parse_meta

__all__ = ["ALGO", "Scanner"]

#: The key algorithm version. Bumping it makes every stored row look
#: unscanned, so a change in how keys are computed triggers a re-sweep
#: instead of silently mixing old keys with new ones in one group.
ALGO = 1

#: How long to wait before the first batch, so the first poll has populated
#: something to scan.
STARTUP_DELAY = 20.0


def _short(value: str) -> str:
    return value[:8] if len(value) > 8 else value


class Scanner:
    """Computes content identity in the background.

    Shaped like the other workers — a ``run`` loop plus a ``trigger`` — but
    the unit of work is an infohash, not an instance, so gating it on one
    instance's poll cycle would serialise it behind that instance's backoff.
    """

    def __init__(
        self, store: Store, hub: Hub, clients: Pool, cfg: ContentConfig, timeout: float
    ) -> None:
        self.store = store
        self.hub = hub
        self.clients = clients
        self.cfg = cfg
        self.timeout = timeout
        self._log = tm_logging.get("content")
        self._wake = asyncio.Event()

    def trigger(self) -> None:
        """Ask for a batch now rather than at the next tick — after a
        resume, or when a poll has just added torrents."""
        self._wake.set()

    async def run(self) -> None:
        """Sweep until cancelled."""
        if not self.cfg.enabled:
            self._log.info("content scan disabled")
            return

        wait = STARTUP_DELAY
        while True:
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._wake.wait(), timeout=wait)
            self._wake.clear()

            try:
                done = await self.batch()
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.error("content scan batch failed", error=str(err))
                wait = self.cfg.idle_interval.total_seconds()
            else:
                # Nothing to do means the sweep has caught up; back off to
                # the idle cadence rather than spinning on an empty query.
                wait = (
                    self.cfg.idle_interval.total_seconds()
                    if done == 0
                    else self.cfg.interval.total_seconds()
                )

    async def batch(self) -> int:
        """Scan up to one batch and report how many were looked at.

        The CLI calls this too, so there is one implementation of the work.
        """
        state = await self.store.scan_state()
        # Pause is read from the database every batch, because `tm content
        # pause` runs in a different process from `tm serve` and the two
        # share only this file.
        if state.paused:
            await self.report()
            return 0

        candidates, cursor = await self.store.next_scan_batch(
            state.cursor, ALGO, self.cfg.max_attempts, int(time.time()), self.cfg.batch
        )

        sweep, sweep_started = state.sweep, state.sweep_started
        if len(candidates) < self.cfg.batch:
            # The sweep reached the end of the key space. Start over from
            # the beginning so new torrents are picked up.
            cursor = ""
            sweep += 1
            sweep_started = int(time.time())

        done = 0
        for candidate in candidates:
            try:
                await self.scan_one(candidate)
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.debug("scan failed", hash=_short(candidate.hash), error=str(err))
            done += 1

        await self.store.save_scan_progress(cursor, sweep, sweep_started, done)
        await self.report()
        if done:
            self._log.debug("content batch complete", scanned=done, sweep=sweep)
        return done

    async def scan_one(self, candidate: ScanCandidate) -> None:
        """Export one torrent and record what its metadata says."""
        try:
            instance = await self.store.get_instance(candidate.instance)
        except NotFoundError:
            return
        # A down or unusable instance must not stall the sweep: the cursor
        # has already moved past this hash, and the next sweep retries it.
        if not instance.enabled or instance.undecryptable:
            return

        client = await self.clients.get(
            instance.id,
            QbitConfig(
                base_url=instance.base_url,
                username=instance.username,
                password=instance.password,
                tls_skip_verify=instance.tls_skip_verify,
                timeout=self.timeout,
            ),
        )

        started = time.perf_counter()
        try:
            data = await client.export(candidate.hash)
        except Exception as err:
            await self._fail(candidate.hash, CONTENT_RETRY, str(err))
            return
        finally:
            metrics.content_export_duration.observe(time.perf_counter() - started)

        try:
            meta = parse_meta(data)
        except Exception as err:
            # Bencode will not parse differently next time.
            await self._fail(candidate.hash, CONTENT_UNSUPPORTED, str(err))
            return

        # A free guard: qBittorrent handing back the wrong file would poison
        # a group silently, and the exported metadata identifies itself.
        if meta.infohash != candidate.hash:
            await self._fail(
                candidate.hash, CONTENT_UNSUPPORTED, f"export returned {_short(meta.infohash)}"
            )
            return

        keys = keys_from(meta)
        if not keys.layout:
            # No usable file list — a v2-only torrent, say. Retrying cannot
            # change that.
            await self._fail(candidate.hash, CONTENT_UNSUPPORTED, "no usable file list")
            return

        await self.store.save_content(
            Content(
                infohash=candidate.hash,
                status=CONTENT_OK,
                algo=ALGO,
                layout_key=keys.layout,
                loose_key=keys.loose,
                piece_digest=keys.piece_digest,
                piece_length=keys.piece_length,
                file_count=keys.file_count,
                content_size=keys.content_size,
                private=meta.private,
                base_name=meta.name,
                scanned_at=int(time.time()),
            )
        )
        metrics.content_scanned.labels(outcome="ok").inc()

    async def _fail(self, infohash: str, status: str, reason: str) -> None:
        """Record why a torrent could not be identified.

        A retry is rescheduled with backoff; an unsupported torrent is left
        alone until something re-arms it.
        """
        attempts = 1
        with contextlib.suppress(NotFoundError):
            attempts = (await self.store.content_for(infohash)).attempts + 1
        metrics.content_scanned.labels(outcome=status).inc()
        await self.store.save_content(
            Content(
                infohash=infohash,
                status=status,  # type: ignore[arg-type]
                algo=ALGO,
                attempts=attempts,
                last_error=reason,
                scanned_at=int(time.time()),
            )
        )

    async def report(self) -> None:
        """Refresh the gauges and push progress to the UI, once per batch."""
        try:
            progress = await self.store.scan_progress()
        except Exception as err:
            self._log.debug("reading scan progress", error=str(err))
            return

        metrics.content_status.labels(status="ok").set(progress.scanned)
        metrics.content_status.labels(status="retry").set(progress.retry)
        metrics.content_status.labels(status="unsupported").set(progress.unsupported)
        metrics.content_pending.set(progress.pending)
        metrics.content_groups.set(progress.groups)
        metrics.content_sweep.set(progress.state.sweep)
        metrics.content_paused.set(1 if progress.state.paused else 0)

        self.hub.publish(
            EVENT_CONTENT,
            0,
            {
                "scanned": progress.scanned,
                "pending": progress.pending,
                "groups": progress.groups,
                "paused": progress.state.paused,
                "sweep": progress.state.sweep,
            },
        )
