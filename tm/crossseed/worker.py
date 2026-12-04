"""The cross-seed worker: works through a run, adds what is approved, and
watches what is rechecking.

A run is worked one content at a time, with a pause between searches —
trackers dislike being searched fast. Its place is a database row, as the
content scan's is: a restart picks it up where it was, and `tm cross-seed
pause` in another process stops it here.

A content is a torrent held on an instance, or an entry of a data folder
read over SSH. Torrents held on several instances, or in several copies,
are one content: searched once.
"""

from __future__ import annotations

import asyncio
import contextlib
import posixpath
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from typing import Any

from tm import logging as tm_logging
from tm.content.keys import piece_digest
from tm.crossseed.inject import check, inject
from tm.crossseed.match import LocalFile, PartialRules, compare, local_files
from tm.crossseed.paths import join
from tm.crossseed.ssh import SSHError, Storage
from tm.indexer import NotConfiguredError, SearchRequest
from tm.models import (
    MATCH_APPROVED,
    MATCH_CHECKING,
    MATCH_FAILED,
    MATCH_INJECTING,
    MATCH_NO_MATCH,
    MATCH_NONE,
    MATCH_PARTIAL,
    MATCH_PENDING,
    MATCH_PROVEN,
    RUN_DONE,
    RUN_FAILED,
    RUN_RUNNING,
    CrossSeedFilters,
    CrossSeedMatch,
    CrossSeedRun,
    CrossSeedSettings,
    TorrentRef,
    TrackerRef,
)
from tm.qbit import Client, Pool
from tm.qbit import Config as QbitConfig
from tm.sse import EVENT_CROSS_SEED, Hub
from tm.store import NotFoundError, RunSource, Store
from tm.torrentfile import parse_meta

__all__ = ["CANDIDATES_PER_TRACKER", "DATA", "CrossSeed", "plan_sources"]

#: Releases fetched per content and tracker, the closest in size first.
CANDIDATES_PER_TRACKER = 3
#: How often rechecks are looked at while any is going.
CHECK_INTERVAL = 10.0
#: How long to sleep with nothing to do.
IDLE = 60.0
#: A data folder's entry, as a source key: data:<instance>:<qBittorrent path>.
DATA = "data:"

Sleep = Callable[[float], Awaitable[None]]


def _query(name: str, held: list[LocalFile]) -> str:
    """What to search for: the release name, a single file's without its
    extension."""
    if len(held) == 1 and "/" not in held[0].path and "." in name:
        stem, _, ext = name.rpartition(".")
        if 1 <= len(ext) <= 4 and ext.isalnum():
            return stem
    return name


def _data_path(source_key: str) -> str:
    return source_key.split(":", 2)[2]


async def plan_sources(
    store: Store, filters: CrossSeedFilters, min_size: int
) -> list[tuple[str, int, str, str, int]]:
    """What a run looks at, in order: one entry per content — a release held
    on three instances is searched once — then each data folder's entries
    that no torrent already covers. A data folder that cannot be read is an
    SSHError: better said when the run starts than found empty."""
    seen: set[str] = set()
    out = []
    held: dict[int, set[str]] = {}
    for t in await store.cross_seed_sources(filters.model_copy(update={"categories": []}), 0):
        with contextlib.suppress(ValueError):
            held.setdefault(t.instance, set()).add(join(t.save_path or "/", t.name))
    if filters.torrents:
        for t in await store.cross_seed_sources(filters, min_size):
            key = t.layout_key or t.infohash
            if key in seen:
                continue
            seen.add(key)
            out.append((key, t.instance, t.infohash, t.name, t.size))
    if filters.data:
        for instance_id in await store.ssh_instances():
            if filters.instances and instance_id not in filters.instances:
                continue
            ssh = await store.instance_ssh(instance_id)
            roots = ssh.data_roots.splitlines()
            if not roots:
                continue
            async with Storage(store, instance_id, ssh) as storage:
                for root in roots:
                    for entry in await storage.entries(root):
                        path = join(root, entry.name)
                        if path in held.get(instance_id, set()):
                            continue
                        if not entry.is_dir and entry.size < min_size:
                            continue
                        out.append(
                            (f"{DATA}{instance_id}:{path}", instance_id, "", entry.name, entry.size)
                        )
    return out


@dataclass(slots=True)
class Held:
    """A content as it is on disk: its files, under ``save_path``."""

    files: list[LocalFile]
    digest: str
    save_path: str


class Skip(Exception):
    """A content not to search, and why."""


class CrossSeed:
    """Started by `tm serve` beside the other workers."""

    def __init__(
        self,
        store: Store,
        hub: Hub | None,
        clients: Pool,
        indexer: Any,
        timeout: float,
        *,
        sleep: Sleep = asyncio.sleep,
    ) -> None:
        self.store = store
        self.hub = hub
        self.clients = clients
        self.indexer = indexer
        self.timeout = timeout
        self.sleep = sleep
        self._wake = asyncio.Event()
        self._log = tm_logging.get("cross-seed")

    def trigger(self) -> None:
        """Do the next piece of work now: a run started, a match approved."""
        self._wake.set()

    async def run(self) -> None:
        wait = 5.0
        while True:
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(self._wake.wait(), timeout=wait)
            self._wake.clear()
            try:
                wait = await self.tick()
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.error("cross-seed step failed", error=str(err))
                wait = IDLE

    async def tick(self) -> float:
        """One round of work; how long until the next."""
        await self.inject_approved()
        checking = await self.check_rechecks()
        run = await self.store.active_cross_seed_run()
        if run is not None and run.state == RUN_RUNNING:
            return await self.step(run)
        return CHECK_INTERVAL if checking else IDLE

    def _publish(self) -> None:
        if self.hub is not None:
            self.hub.publish(EVENT_CROSS_SEED, self.store.revision, {})

    async def _client(self, instance_id: int) -> Client:
        instance = await self.store.get_instance(instance_id)
        if instance.undecryptable:
            raise RuntimeError(f"{instance.name}: its password cannot be decrypted")
        return await self.clients.get(
            instance.id,
            QbitConfig(
                base_url=instance.base_url,
                username=instance.username,
                password=instance.password,
                tls_skip_verify=instance.tls_skip_verify,
                timeout=self.timeout,
            ),
        )

    # ── A run ────────────────────────────────────────────────────────────

    async def step(self, run: CrossSeedRun) -> float:
        """Work through the run's next content; the pause before the one
        after — the search delay when a tracker was searched."""
        source = await self.store.run_source(run.id, run.position)
        if source is None:
            await self.store.set_cross_seed_run_state(run.id, RUN_DONE)
            self._log.info("cross-seed run done", run=run.id, found=run.found)
            self._publish()
            return 0.0
        settings = await self.store.cross_seed_settings()
        try:
            outcome, detail, found = await self._search(run, source, settings)
        except Skip as skip:
            outcome, detail, found = "skipped", str(skip), 0
        except NotConfiguredError as err:
            await self.store.set_cross_seed_run_state(run.id, RUN_FAILED, str(err))
            self._publish()
            return IDLE
        except asyncio.CancelledError:
            raise
        except Exception as err:
            outcome, detail, found = "failed", str(err), 0
        await self.store.finish_run_source(run.id, source.position, outcome, detail, found)
        self._publish()
        return float(settings.delay_s) if outcome == "searched" else 0.0

    async def _held(self, source: RunSource, settings: CrossSeedSettings) -> Held:
        """The content's files as they are now; Skip when it is not there,
        not complete, or too small."""
        if source.source_key.startswith(DATA):
            path = _data_path(source.source_key)
            ssh = await self.store.instance_ssh(source.instance)
            async with Storage(self.store, source.instance, ssh) as storage:
                files = [LocalFile(p, s) for p, s in await storage.walk(path)]
            if sum(f.size for f in files) < settings.min_size_bytes:
                raise Skip("smaller than the minimum size")
            return Held(files, "", posixpath.dirname(path) or "/")
        try:
            torrent = await self.store.get_torrent(
                TorrentRef(instance=source.instance, hash=source.infohash)
            )
        except NotFoundError as err:
            raise Skip("no longer on its instance") from err
        if torrent.progress < 1:
            raise Skip("no longer complete")
        client = await self._client(source.instance)
        files = local_files(await client.files(source.infohash))
        return Held(files, await self._digest(client, source.infohash), torrent.save_path)

    async def _search(
        self, run: CrossSeedRun, source: RunSource, settings: CrossSeedSettings
    ) -> tuple[str, str, int]:
        """(outcome, detail, matches found) for one content."""
        holding = await self.store.trackers_holding(source.source_key)
        wanted = [t for t in run.trackers if t not in holding]
        if not wanted:
            raise Skip("already on every chosen tracker")
        if not run.again and settings.research_days:
            cutoff = int(time.time()) - settings.research_days * 86400
            last = await self.store.last_searched(source.source_key)
            wanted = [t for t in wanted if last.get(t, 0) < cutoff]
            if not wanted:
                raise Skip(f"searched within {settings.research_days} days")

        held = await self._held(source, settings)
        trackers = {k.id: k for k in await self.store.list_trackers()}
        slugs = {trackers[t].slug: t for t in wanted if t in trackers and trackers[t].prowlarr_id}
        if not slugs:
            raise Skip("no chosen tracker is searchable through Prowlarr")
        result = await self.indexer.search(
            SearchRequest(query=_query(source.name, held.files), trackers=list(slugs))
        )
        await self.store.save_searches(source.source_key, list(slugs.values()))

        total = sum(f.size for f in held.files)
        ssh = await self.store.instance_ssh(source.instance)
        partial_ok = settings.partial and ssh.configured and bool(ssh.link_dir)
        tolerance = settings.size_tolerance if partial_ok else 0.0
        by_tracker: dict[str, list[Any]] = {}
        for item in result.items:
            if item.tracker.slug not in slugs or item.local.present_on or not item.downloadable:
                continue
            # Prowlarr's size may count padding; the comparison is exact.
            if abs(item.size - total) > max(total * max(tolerance, 0.01), 1):
                continue
            by_tracker.setdefault(item.tracker.slug, []).append(item)
        candidates = [
            item
            for items in by_tracker.values()
            for item in sorted(items, key=lambda i: abs(i.size - total))[:CANDIDATES_PER_TRACKER]
        ]
        known = await self.store.known_cross_seed_guids(
            source.instance, [c.guid for c in candidates]
        )
        rules = (
            PartialRules(settings.partial_threshold, settings.small_file_bytes)
            if partial_ok
            else None
        )
        found = 0
        for item in candidates:
            if item.guid in known:
                continue
            release = self.indexer.release(item.guid)
            if release is None:
                continue
            try:
                data = await self.indexer.download(release)
                meta = parse_meta(data)
            except Exception as err:
                self._log.warning("cross-seed fetch failed", title=item.title, error=str(err))
                continue
            if await self.store.cross_seed_instances(meta.infohash):
                continue
            comparison = compare(held.files, held.digest, meta, partial=rules)
            evidence = comparison.evidence() | {"piece_length": meta.piece_length}
            kind = comparison.kind
            if kind == MATCH_NONE:
                state = MATCH_NO_MATCH
            elif kind == MATCH_PROVEN and settings.auto_proven:
                state = MATCH_APPROVED
            else:
                state = MATCH_PENDING
            await self.store.save_cross_seed_match(
                CrossSeedMatch(
                    run_id=run.id,
                    source_key=source.source_key,
                    instance=source.instance,
                    source_hash=source.infohash,
                    source_name=source.name,
                    save_path=held.save_path,
                    tracker=TrackerRef(slug=item.tracker.slug, name=item.tracker.name),
                    title=item.title,
                    size=meta.total_length,
                    infohash=meta.infohash,
                    kind=kind,
                    renamed=comparison.renamed,
                    state=state,
                    evidence=evidence,
                ),
                item.guid,
                data if kind != MATCH_NONE else b"",
            )
            if kind != MATCH_NONE:
                found += 1
                self._log.info(
                    "cross-seed match",
                    kind=kind,
                    tracker=item.tracker.slug,
                    title=item.title,
                    state=state,
                )
        if found:
            self.trigger()
        return "searched", f"{len(candidates)} compared, {found} matched", found

    async def _digest(self, client: Client, infohash: str) -> str:
        """The held torrent's piece digest: the content scan's, or worked
        out from its .torrent when the scan has not been there yet."""
        try:
            content = await self.store.content_for(infohash)
            if content.piece_digest:
                return content.piece_digest
        except NotFoundError:
            pass
        meta = parse_meta(await client.export(infohash))
        return piece_digest(meta.piece_length, meta.pieces)

    # ── Adding and checking ──────────────────────────────────────────────

    async def _link(self, match: CrossSeedMatch, data: bytes) -> CrossSeedMatch:
        """Hardlink the held files where the release wants them, in the link
        folder: the match as it is then added — at the link folder, nothing
        to rename. Every link made is recorded before anything else."""
        ssh = await self.store.instance_ssh(match.instance)
        if not ssh.link_dir:
            raise SSHError("the instance has no link folder for hardlinks")
        base = join(ssh.link_dir, match.tracker.slug if match.tracker else "cross-seed")
        mapping = match.evidence.get("mapping", [])
        links: list[str] = []
        evidence = dict(match.evidence)
        try:
            async with Storage(self.store, match.instance, ssh) as storage:
                try:
                    for release_path, held_path in mapping:
                        # join() refuses a release path that climbs out.
                        await storage.link(
                            join(match.save_path, held_path), join(base, release_path)
                        )
                finally:
                    links = list(storage.made)
                    evidence = {**match.evidence, "links": links, "linked_at": base}
                    await self.store.set_cross_seed_match(
                        match.id, MATCH_INJECTING, evidence=evidence
                    )
        except (SSHError, ValueError):
            await self._unlink(match.instance, links)
            raise
        return match.model_copy(
            update={
                "save_path": base,
                "evidence": {**evidence, "mapping": [[r, r] for r, _ in mapping]},
            }
        )

    async def _unlink(self, instance_id: int, links: list[str]) -> list[str]:
        """Remove links tm made; those that could not be."""
        if not links:
            return []
        try:
            ssh = await self.store.instance_ssh(instance_id)
            async with Storage(self.store, instance_id, ssh) as storage:
                return await storage.unlink(links)
        except SSHError as err:
            self._log.warning("cross-seed unlink failed", error=str(err))
            return links

    def _linked(self, match: CrossSeedMatch, link_dir: str) -> bool:
        """Added through hardlinks: a partial match always — it downloads
        what is missing, and only ever into the link folder — and a data
        folder's match when there is a link folder, so qBittorrent seeds
        from links rather than from the library itself."""
        return match.kind == MATCH_PARTIAL or (match.source_key.startswith(DATA) and bool(link_dir))

    async def inject_approved(self) -> None:
        settings = await self.store.cross_seed_settings()
        for match in await self.store.cross_seed_matches(states=[MATCH_APPROVED]):
            if not await self.store.set_cross_seed_match(
                match.id, MATCH_INJECTING, only_from=(MATCH_APPROVED,)
            ):
                continue
            target = match
            try:
                client = await self._client(match.instance)
                data = await self.store.cross_seed_torrent(match.id)
                ssh = await self.store.instance_ssh(match.instance)
                if self._linked(match, ssh.link_dir):
                    target = await self._link(match, data)
                outcome = await inject(
                    client, target, data, settings, sleep=self.sleep, linked=target is not match
                )
            except asyncio.CancelledError:
                raise
            except Exception as err:
                await self._unlink(match.instance, target.evidence.get("links", []))
                await self.store.set_cross_seed_match(
                    match.id, MATCH_FAILED, error=str(err), evidence=match.evidence
                )
                self._log.warning("cross-seed add failed", match=match.id, error=str(err))
                continue
            if outcome.state == MATCH_FAILED:
                await self._unlink(match.instance, target.evidence.get("links", []))
            await self.store.set_cross_seed_match(
                match.id,
                outcome.state,
                error=outcome.error,
                evidence=target.evidence if target is not match else None,
                checking_at=int(time.time()) if outcome.state == MATCH_CHECKING else None,
            )
            self._log.info("cross-seed added", match=match.id, state=outcome.state)
        self._publish()

    async def check_rechecks(self) -> bool:
        """Settle what has finished rechecking; whether any is still going."""
        going = False
        for match in await self.store.cross_seed_matches(states=[MATCH_CHECKING]):
            try:
                client = await self._client(match.instance)
                outcome = await check(
                    client, match, await self.store.cross_seed_checking_since(match.id)
                )
            except asyncio.CancelledError:
                raise
            except Exception as err:
                self._log.warning("cross-seed check failed", match=match.id, error=str(err))
                going = True
                continue
            if outcome is None:
                going = True
                continue
            error = outcome.error
            if outcome.state == MATCH_FAILED:
                left = await self._unlink(match.instance, match.evidence.get("links", []))
                if left:
                    error += f"; {len(left)} link(s) could not be removed"
            await self.store.set_cross_seed_match(
                match.id, outcome.state, error=error, evidence=outcome.evidence
            )
            if outcome.state == MATCH_CHECKING:
                going = True
            else:
                self._log.info("cross-seed checked", match=match.id, state=outcome.state)
                self._publish()
        return going
