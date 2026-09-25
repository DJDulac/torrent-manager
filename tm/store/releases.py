"""Releases and works: filing held torrents, and editing what was filed.

A release is one specific upload. Every torrent tm holds belongs to exactly
one, found by infohash or — when the infohash differs but the files do not —
by ``layout_key``. A release is Unsorted until it is filed into a work, and
who filed it decides who may move it:

    manual  >  legacy (an import)  >  qbit (the category mapping)  >  Unsorted

An automatic placement only ever fills a lower one. Nothing automatic moves
a release someone filed by hand.
"""

from __future__ import annotations

import asyncio
import base64
import json
from collections.abc import Sequence
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any

import aiosqlite

from tm.models import HeldCopy, LibraryRelease, TorrentRef
from tm.store.base import (
    DuplicateError,
    InvalidError,
    NotFoundError,
    StoreBase,
    now,
    placeholders,
)

if TYPE_CHECKING:
    from tm.library.parse import Parsed

__all__ = [
    "PLACEMENTS",
    "AssignReport",
    "CatalogueItem",
    "ImportCounts",
    "ReleaseQueries",
    "SyncReport",
    "UnsortedFilter",
    "UnsortedPage",
    "WriteBack",
    "find_work",
    "merge_work_rows",
]

#: Who filed a release, in precedence order. See the module docstring.
PLACEMENTS = {"": 0, "qbit": 1, "legacy": 2, "manual": 3}

#: SQLite's variable limit is far higher on any current build, but a batch
#: of a few thousand ids is also a few thousand-character statement; chunk.
CHUNK = 900

#: Filing by filter selects every matching release, not a page of them.
#: Past this, narrow the filter — a mistake at that size is expensive.
MAX_BY_FILTER = 20_000


@dataclass(slots=True)
class SyncReport:
    """What one pass of :meth:`ReleaseQueries.sync_held_releases` did."""

    created: int = 0
    attached: int = 0
    backfilled: int = 0
    merged: int = 0
    placed: int = 0


@dataclass(frozen=True, slots=True)
class WriteBack:
    """A held torrent whose qBittorrent category should become ``target``."""

    ref: TorrentRef
    current: str
    target: str


@dataclass(slots=True)
class AssignReport:
    assigned: int = 0
    # Releases a lower-precedence placement was not allowed to move.
    skipped: int = 0
    works_created: int = 0
    write_back: list[WriteBack] = field(default_factory=list)
    # The releases actually filed, in order.
    filed: list[int] = field(default_factory=list)


@dataclass(slots=True)
class CatalogueItem:
    """One release from an imported catalogue, as plain data: the store
    knows nothing of where it came from."""

    legacy_id: int
    name: str
    size: int = 0
    title_hint: str = ""
    synced_at: int = 0
    # (infohash, where it came from): every upload the catalogue knew of.
    hashes: list[tuple[str, str]] = field(default_factory=list)
    # (tracker id, page url): where the catalogue saw it.
    presence: list[tuple[int, str]] = field(default_factory=list)
    texts: dict[str, str] = field(default_factory=dict)
    # From a .torrent file, when the catalogue kept one.
    layout_key: str = ""
    file_count: int = 0


@dataclass(slots=True)
class ImportCounts:
    created: int = 0
    updated: int = 0
    # Rows that joined a release tm already had — held, most usefully.
    joined: int = 0
    merged: int = 0


@dataclass(slots=True)
class UnsortedFilter:
    query: str = ""
    tracker: str = ""
    # A qBittorrent category name; "-" for torrents with none.
    qbit: str = ""
    instance: int = 0
    limit: int = 100
    cursor: str = ""


@dataclass(slots=True)
class UnsortedPage:
    items: list[LibraryRelease] = field(default_factory=list)
    total: int = 0
    next_cursor: str = ""


def _chunks(ids: Sequence[int]) -> list[Sequence[int]]:
    return [ids[i : i + CHUNK] for i in range(0, len(ids), CHUNK)]


def _encode_cursor(name: str, rid: int) -> str:
    raw = json.dumps([name, rid], separators=(",", ":")).encode()
    return base64.urlsafe_b64encode(raw).decode().rstrip("=")


def _decode_cursor(text: str) -> tuple[str, int]:
    try:
        name, rid = json.loads(base64.urlsafe_b64decode(text + "=" * (-len(text) % 4)))
        return str(name), int(rid)
    except (ValueError, TypeError) as err:
        raise InvalidError(f"invalid cursor: {err}") from err


# ── Shared with the category code ────────────────────────────────────────


async def find_work(conn: aiosqlite.Connection, sub_id: int, keys: Sequence[str]) -> int | None:
    """The work in a subcategory answering to any of ``keys``: its own key,
    or one it has had before (see migration 0007).

    Two indexed lookups joined by UNION, not one query with OR: SQLite uses
    no index across an OR, so that form scanned every work in the
    subcategory for each lookup — quadratic, and a Movies subcategory of
    19,000 works stalled an import for minutes. The CROSS JOIN fixes the
    join order so the alias half starts from its key index.
    """
    if not keys:
        return None
    marks = placeholders(len(keys))
    async with conn.execute(
        f"""SELECT id FROM works WHERE subcategory_id = ? AND work_key IN ({marks})
            UNION
            SELECT a.work_id FROM work_aliases a CROSS JOIN works w ON w.id = a.work_id
            WHERE a.work_key IN ({marks}) AND w.subcategory_id = ?
            ORDER BY 1 LIMIT 1""",
        (sub_id, *keys, *keys, sub_id),
    ) as cursor:
        row = await cursor.fetchone()
    return int(row[0]) if row else None


async def work_keys(conn: aiosqlite.Connection, work_id: int) -> list[str]:
    async with conn.execute(
        """SELECT work_key FROM works WHERE id = ?
           UNION SELECT work_key FROM work_aliases WHERE work_id = ?""",
        (work_id, work_id),
    ) as cursor:
        return [row[0] for row in await cursor.fetchall()]


async def merge_work_rows(conn: aiosqlite.Connection, from_id: int, into_id: int) -> None:
    """Fold one work into another. Releases move; every key the old work
    answered to now finds the new one; a per-work ignore the target has not
    decided is carried over."""
    stamp = now()
    await conn.execute(
        "UPDATE releases SET work_id = ?, updated_at = ? WHERE work_id = ?",
        (into_id, stamp, from_id),
    )
    await conn.execute(
        """INSERT OR IGNORE INTO work_aliases (work_id, work_key)
           SELECT ?, work_key FROM works WHERE id = ?
           UNION SELECT ?, work_key FROM work_aliases WHERE work_id = ?""",
        (into_id, from_id, into_id, from_id),
    )
    await conn.execute(
        """INSERT OR IGNORE INTO work_ignores (work_id, tracker_id, ignored)
           SELECT ?, tracker_id, ignored FROM work_ignores WHERE work_id = ?""",
        (into_id, from_id),
    )
    await conn.execute("DELETE FROM works WHERE id = ?", (from_id,))
    await conn.execute("UPDATE works SET updated_at = ? WHERE id = ?", (stamp, into_id))


async def prune_empty_works(
    conn: aiosqlite.Connection, work_ids: Sequence[int] | None = None
) -> int:
    """Delete works left with no releases, except locked ones: a work
    someone renamed or merged into keeps that decision for the next release
    that parses to it."""
    scope = ""
    args: list[Any] = []
    if work_ids is not None:
        if not work_ids:
            return 0
        scope = f" AND id IN ({placeholders(len(work_ids))})"
        args = list(work_ids)
    cursor = await conn.execute(
        f"""DELETE FROM works WHERE locked = 0
              AND NOT EXISTS (SELECT 1 FROM releases r WHERE r.work_id = works.id){scope}""",
        args,
    )
    return cursor.rowcount


class ReleaseQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    # ── Held torrents → releases ─────────────────────────────────────────

    async def sync_held_releases(self) -> SyncReport:
        """Make sure every held torrent belongs to a release, and file what
        the qBittorrent mapping can.

        Idempotent and cheap when nothing changed, so it can run on a timer.
        It never deletes a release: a torrent removed from an instance leaves
        its release — and whoever filed it — in place, because an instance
        briefly missing must not cost a thousand manual filings.
        """
        report = SyncReport()
        stamp = now()
        async with self.transaction() as conn:
            # Attach: an unseen infohash whose files match a known release.
            cursor = await conn.execute(
                """INSERT INTO release_hashes (infohash, release_id, source)
                   SELECT t.infohash, MIN(r.id), 'held'
                   FROM (SELECT DISTINCT infohash FROM torrents) t
                   JOIN torrent_content c ON c.infohash = t.infohash
                    AND c.status = 'ok' AND c.layout_key != ''
                   JOIN releases r ON r.layout_key = c.layout_key
                   WHERE t.infohash NOT IN (SELECT infohash FROM release_hashes)
                   GROUP BY t.infohash"""
            )
            report.attached = cursor.rowcount

            # Create: what is left. Hashes sharing a layout become one release.
            async with conn.execute(
                """SELECT t.infohash, MAX(t.name), MAX(t.size),
                          COALESCE(MAX(c.layout_key), ''), COALESCE(MAX(c.file_count), 0),
                          COALESCE(MAX(c.content_size), 0)
                   FROM torrents t
                   LEFT JOIN torrent_content c ON c.infohash = t.infohash AND c.status = 'ok'
                   WHERE t.infohash NOT IN (SELECT infohash FROM release_hashes)
                   GROUP BY t.infohash"""
            ) as rows:
                fresh = list(await rows.fetchall())
            by_layout: dict[str, list[Any]] = {}
            singles: list[Any] = []
            for row in fresh:
                (by_layout.setdefault(row[3], []) if row[3] else singles).append(row)
            groups = [*by_layout.values(), *([row] for row in singles)]
            for group in groups:
                _, name, size, layout, files, content_size = group[0]
                cursor = await conn.execute(
                    """INSERT INTO releases (name, size, file_count, layout_key, origin,
                                             placed_by, created_at, updated_at)
                       VALUES (?, ?, ?, ?, 'held', '', ?, ?)""",
                    (name, content_size or size, files, layout, stamp, stamp),
                )
                await conn.executemany(
                    "INSERT INTO release_hashes (infohash, release_id, source) VALUES (?, ?, 'held')",
                    [(row[0], cursor.lastrowid) for row in group],
                )
            report.created = len(groups)

            # Backfill: a release made before its torrent was scanned learns
            # its layout, true size and file count now.
            cursor = await conn.execute(
                """UPDATE releases SET
                     layout_key = c.layout_key, file_count = c.file_count,
                     size = CASE WHEN c.content_size > 0 THEN c.content_size ELSE releases.size END,
                     updated_at = ?
                   FROM (SELECT h.release_id, MAX(c.layout_key) AS layout_key,
                                MAX(c.file_count) AS file_count, MAX(c.content_size) AS content_size
                         FROM release_hashes h
                         JOIN torrent_content c ON c.infohash = h.infohash
                          AND c.status = 'ok' AND c.layout_key != ''
                         GROUP BY h.release_id) c
                   WHERE releases.id = c.release_id AND releases.layout_key = ''""",
                (stamp,),
            )
            report.backfilled = cursor.rowcount

            # Merge: two releases found to hold the same files are one.
            report.merged = await self._merge_same_layout(conn)

        report.placed = await self.place_by_qbit()
        return report

    async def _merge_same_layout(self, conn: aiosqlite.Connection) -> int:
        async with conn.execute(
            """SELECT id, layout_key, placed_by, work_id, legacy_id, title_hint FROM releases
               WHERE layout_key IN (SELECT layout_key FROM releases WHERE layout_key != ''
                                    GROUP BY layout_key HAVING COUNT(*) > 1)
               ORDER BY layout_key, id"""
        ) as cursor:
            rows = list(await cursor.fetchall())
        by_layout: dict[str, list[Any]] = {}
        for row in rows:
            by_layout.setdefault(row[1], []).append(row)

        merged = 0
        emptied: list[int] = []
        for group in by_layout.values():
            # The survivor is whichever was filed with the most authority.
            group.sort(key=lambda r: (-PLACEMENTS.get(r[2], 0), r[0]))
            survivor = group[0]
            for other in group[1:]:
                await self._absorb_release(conn, survivor, other)
                if other[3] is not None and other[3] != survivor[3]:
                    emptied.append(other[3])
                merged += 1
        await prune_empty_works(conn, emptied)
        return merged

    async def _absorb_release(self, conn: aiosqlite.Connection, into: Any, other: Any) -> None:
        into_id, other_id = into[0], other[0]
        await conn.execute(
            "UPDATE release_hashes SET release_id = ? WHERE release_id = ?", (into_id, other_id)
        )
        for table, columns in (
            ("release_presence", "tracker_id, url, source, seen_at"),
            ("release_texts", "kind, body"),
        ):
            await conn.execute(
                f"""INSERT OR IGNORE INTO {table} (release_id, {columns})
                    SELECT ?, {columns} FROM {table} WHERE release_id = ?""",
                (into_id, other_id),
            )
        # Carry over what only the other had; legacy_id is UNIQUE, so it is
        # freed on the other before it is set on the survivor.
        if into[4] is None and other[4] is not None:
            await conn.execute("UPDATE releases SET legacy_id = NULL WHERE id = ?", (other_id,))
            await conn.execute(
                "UPDATE releases SET legacy_id = ? WHERE id = ?", (other[4], into_id)
            )
        if not into[5] and other[5]:
            await conn.execute(
                "UPDATE releases SET title_hint = ? WHERE id = ?", (other[5], into_id)
            )
        await conn.execute("DELETE FROM releases WHERE id = ?", (other_id,))

    async def place_by_qbit(self) -> int:
        """File Unsorted releases whose held torrents carry a mapped
        qBittorrent category. A release whose copies disagree — mapped to
        two subcategories on two instances — is left for a person."""
        rows = await self.fetch_all(
            """SELECT r.id, MIN(q.subcategory_id)
               FROM releases r
               JOIN release_hashes h ON h.release_id = r.id
               JOIN torrents t ON t.infohash = h.infohash
               JOIN category_qbit q ON q.qbit_category = t.category
               WHERE r.work_id IS NULL
               GROUP BY r.id
               HAVING COUNT(DISTINCT q.subcategory_id) = 1"""
        )
        by_sub: dict[int, list[int]] = {}
        for rid, sub in rows:
            by_sub.setdefault(sub, []).append(rid)
        placed = 0
        for sub, ids in by_sub.items():
            placed += (await self.assign_releases(ids, sub, placed_by="qbit")).assigned
        return placed

    # ── Importing a catalogue ────────────────────────────────────────────

    async def tracker_for_host(self, host: str) -> int | None:
        return await self.fetch_value(
            "SELECT tracker_id FROM tracker_hosts WHERE host = ?", (host.lower(),)
        )

    async def import_catalogue(
        self, items: Sequence[CatalogueItem], source: str
    ) -> tuple[dict[int, int], ImportCounts]:
        """Write a batch of catalogue rows, in one transaction. Returns each
        row's release id, by legacy id.

        A row finds its release by legacy id first, then by any of its
        hashes — which is how a catalogue entry joins the release of a
        torrent tm already holds. Rows found to span several releases fold
        them into one, keeping the placement with the most authority.
        Re-importing is idempotent: nothing is duplicated, and what the
        release already has is kept over what the catalogue says.
        """
        counts = ImportCounts()
        ids: dict[int, int] = {}
        if not items:
            return ids, counts
        stamp = now()
        async with self.transaction() as conn:
            legacy = [i.legacy_id for i in items]
            by_legacy: dict[int, int] = {}
            for chunk in _chunks(legacy):
                async with conn.execute(
                    f"""SELECT legacy_id, id FROM releases
                        WHERE legacy_id IN ({placeholders(len(chunk))})""",
                    list(chunk),
                ) as cursor:
                    by_legacy.update({row[0]: row[1] for row in await cursor.fetchall()})
            hashes = sorted({h for i in items for h, _ in i.hashes})
            by_hash: dict[str, int] = {}
            for start in range(0, len(hashes), CHUNK):
                chunk_h = hashes[start : start + CHUNK]
                async with conn.execute(
                    f"""SELECT infohash, release_id FROM release_hashes
                        WHERE infohash IN ({placeholders(len(chunk_h))})""",
                    chunk_h,
                ) as cursor:
                    by_hash.update({row[0]: row[1] for row in await cursor.fetchall()})

            for item in items:
                found = {by_hash[h] for h, _ in item.hashes if h in by_hash}
                if item.legacy_id in by_legacy:
                    found.add(by_legacy[item.legacy_id])
                if len(found) > 1:
                    release_id = await self._fold(conn, sorted(found))
                    counts.merged += len(found) - 1
                    # The folded releases are gone; later rows in this batch
                    # must find the survivor, not write against a deleted id.
                    for infohash, owner in by_hash.items():
                        if owner in found:
                            by_hash[infohash] = release_id
                    for legacy_id, owner in by_legacy.items():
                        if owner in found:
                            by_legacy[legacy_id] = release_id
                elif found:
                    release_id = found.pop()
                else:
                    release_id = 0

                if release_id:
                    counts.updated += 1
                    if item.legacy_id not in by_legacy:
                        counts.joined += 1
                    # What the release already knows wins; the catalogue
                    # fills gaps. legacy_id is UNIQUE, so another release
                    # holding it would have been found and folded above.
                    await conn.execute(
                        """UPDATE releases SET
                             legacy_id = COALESCE(legacy_id, ?),
                             title_hint = CASE WHEN title_hint = '' THEN ? ELSE title_hint END,
                             size = CASE WHEN size = 0 THEN ? ELSE size END,
                             file_count = CASE WHEN file_count = 0 THEN ? ELSE file_count END,
                             layout_key = CASE WHEN layout_key = '' THEN ? ELSE layout_key END,
                             synced_at = MAX(synced_at, ?), updated_at = ?
                           WHERE id = ?""",
                        (
                            item.legacy_id,
                            item.title_hint,
                            item.size,
                            item.file_count,
                            item.layout_key,
                            item.synced_at,
                            stamp,
                            release_id,
                        ),
                    )
                else:
                    cursor = await conn.execute(
                        """INSERT INTO releases (name, size, file_count, layout_key, origin,
                                                 placed_by, legacy_id, title_hint, synced_at,
                                                 created_at, updated_at)
                           VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?)""",
                        (
                            item.name,
                            item.size,
                            item.file_count,
                            item.layout_key,
                            source,
                            item.legacy_id,
                            item.title_hint,
                            item.synced_at,
                            stamp,
                            stamp,
                        ),
                    )
                    release_id = int(cursor.lastrowid or 0)
                    counts.created += 1
                ids[item.legacy_id] = release_id
                by_legacy[item.legacy_id] = release_id

                for infohash, where in item.hashes:
                    # A hash already on another release stays there: it
                    # was folded above if this row found it.
                    await conn.execute(
                        """INSERT OR IGNORE INTO release_hashes (infohash, release_id, source)
                           VALUES (?, ?, ?)""",
                        (infohash, release_id, where),
                    )
                    by_hash.setdefault(infohash, release_id)
                for tracker_id, url in item.presence:
                    await conn.execute(
                        """INSERT INTO release_presence (release_id, tracker_id, url, source, seen_at)
                           VALUES (?, ?, ?, ?, ?)
                           ON CONFLICT(release_id, tracker_id) DO UPDATE SET
                             url = excluded.url, seen_at = MAX(seen_at, excluded.seen_at)""",
                        (release_id, tracker_id, url, source, item.synced_at),
                    )
                for kind, body in item.texts.items():
                    await conn.execute(
                        """INSERT INTO release_texts (release_id, kind, body) VALUES (?, ?, ?)
                           ON CONFLICT(release_id, kind) DO UPDATE SET body = excluded.body""",
                        (release_id, kind, body),
                    )
        return ids, counts

    async def attach_texts(
        self,
        hashes: list[tuple[str, str]],
        layout_key: str,
        texts: dict[str, str],
    ) -> int | None:
        """Attach texts to the release these infohashes or this layout name,
        for a description folder whose catalogue row is gone.

        An infohash is exact. A layout is only trusted when one release has
        it: two releases with the same files and no shared hash are a choice
        this should not make. Returns the release, or None when nothing (or
        more than one thing) matched."""
        async with self.transaction() as conn:
            release_id: int | None = None
            for infohash, _ in hashes:
                async with conn.execute(
                    "SELECT release_id FROM release_hashes WHERE infohash = ?", (infohash,)
                ) as cursor:
                    row = await cursor.fetchone()
                if row is not None:
                    release_id = int(row[0])
                    break
            if release_id is None and layout_key:
                async with conn.execute(
                    "SELECT id FROM releases WHERE layout_key = ? LIMIT 2", (layout_key,)
                ) as cursor:
                    rows = list(await cursor.fetchall())
                if len(rows) == 1:
                    release_id = int(rows[0][0])
            if release_id is None:
                return None
            for infohash, where in hashes:
                await conn.execute(
                    """INSERT OR IGNORE INTO release_hashes (infohash, release_id, source)
                       VALUES (?, ?, ?)""",
                    (infohash, release_id, where),
                )
            for kind, body in texts.items():
                await conn.execute(
                    """INSERT INTO release_texts (release_id, kind, body) VALUES (?, ?, ?)
                       ON CONFLICT(release_id, kind) DO UPDATE SET body = excluded.body""",
                    (release_id, kind, body),
                )
        return release_id

    async def _fold(self, conn: aiosqlite.Connection, release_ids: list[int]) -> int:
        """Fold several releases into the one filed with most authority."""
        async with conn.execute(
            f"""SELECT id, layout_key, placed_by, work_id, legacy_id, title_hint FROM releases
                WHERE id IN ({placeholders(len(release_ids))})""",
            release_ids,
        ) as cursor:
            rows = list(await cursor.fetchall())
        rows.sort(key=lambda r: (-PLACEMENTS.get(r[2], 0), r[0]))
        survivor = rows[0]
        emptied = []
        for other in rows[1:]:
            await self._absorb_release(conn, survivor, other)
            if other[3] is not None and other[3] != survivor[3]:
                emptied.append(other[3])
        await prune_empty_works(conn, emptied)
        return int(survivor[0])

    # ── Filing ───────────────────────────────────────────────────────────

    async def assign_releases(
        self, release_ids: Sequence[int], sub_id: int, *, placed_by: str = "manual"
    ) -> AssignReport:
        """File releases into a subcategory, each into the work its name
        parses to — created if the subcategory has none yet.

        ``placed_by`` is who is doing it. A manual filing always applies; an
        automatic one only where it outranks what is there.
        """
        if placed_by not in PLACEMENTS or not placed_by:
            raise InvalidError(f"unknown placement {placed_by!r}")
        report = AssignReport()
        ids = sorted(set(release_ids))
        if not ids:
            return report

        async with (
            self._conn() as conn,
            conn.execute(
                "SELECT id, parent_id, name, kind FROM categories WHERE id = ?", (sub_id,)
            ) as cursor,
        ):
            sub = await cursor.fetchone()
        if sub is None:
            raise NotFoundError(f"no category {sub_id}")
        if sub[1] is None:
            raise InvalidError(
                f"{sub[2]!r} is a top-level category; content is filed in one of its subcategories"
            )
        kind = sub[3]

        rows: list[Any] = []
        for chunk in _chunks(ids):
            rows += await self.fetch_all(
                f"""SELECT id, name, title_hint, placed_by, work_id FROM releases
                    WHERE id IN ({placeholders(len(chunk))})""",
                list(chunk),
            )
        if len(rows) != len(ids):
            missing = sorted(set(ids) - {r[0] for r in rows})
            raise NotFoundError(f"no release {', '.join(map(str, missing[:10]))}")

        # Imported here, not at the top: the parser uses the content
        # package's normaliser, and that package imports the store — a cycle
        # at import time, though not at call time.
        from tm.library.parse import parse_many

        rank = PLACEMENTS[placed_by]
        eligible = [r for r in rows if placed_by == "manual" or PLACEMENTS.get(r[3], 0) < rank]
        # Parsing is CPU work; a few thousand names would stall every request.
        parsed: list[Parsed] = await asyncio.to_thread(
            parse_many, [(r[1], r[2]) for r in eligible], kind
        )
        report = await self.file_parsed(
            sub_id,
            kind,
            [(r[0], where) for r, where in zip(eligible, parsed, strict=True)],
            placed_by=placed_by,
        )
        report.skipped += len(rows) - len(eligible)
        report.write_back = await self.qbit_mismatches(release_ids=report.filed)
        return report

    async def file_parsed(
        self, sub_id: int, kind: str, items: Sequence[tuple[int, Parsed]], *, placed_by: str
    ) -> AssignReport:
        """File releases whose names are already parsed — by the import,
        which parses on every core rather than in one thread.

        Precedence is checked again here, inside the transaction: a release
        filed by hand while a long import was parsing keeps its filing.
        """
        report = AssignReport()
        rank = PLACEMENTS[placed_by]
        stamp = now()
        async with self.transaction() as conn:
            current: dict[int, tuple[str, int | None]] = {}
            ids = [rid for rid, _ in items]
            for chunk in _chunks(ids):
                async with conn.execute(
                    f"""SELECT id, placed_by, work_id FROM releases
                        WHERE id IN ({placeholders(len(chunk))})""",
                    list(chunk),
                ) as cursor:
                    current.update({row[0]: (row[1], row[2]) for row in await cursor.fetchall()})

            known: dict[str, int] = {}
            previous: set[int] = set()
            for rid, where in items:
                if rid not in current:
                    continue
                placed, old_work = current[rid]
                if placed_by != "manual" and PLACEMENTS.get(placed, 0) >= rank:
                    report.skipped += 1
                    continue
                work_id = known.get(where.key)
                if work_id is None:
                    work_id = await find_work(conn, sub_id, [where.key])
                if work_id is None:
                    cursor = await conn.execute(
                        """INSERT INTO works (subcategory_id, kind, work_key, title, year,
                                              created_at, updated_at)
                           VALUES (?, ?, ?, ?, ?, ?, ?)""",
                        (sub_id, kind, where.key, where.title, where.year, stamp, stamp),
                    )
                    work_id = int(cursor.lastrowid or 0)
                    await conn.execute(
                        "INSERT INTO work_aliases (work_id, work_key) VALUES (?, ?)",
                        (work_id, where.key),
                    )
                    report.works_created += 1
                known[where.key] = work_id
                if old_work is not None and old_work != work_id:
                    previous.add(old_work)
                await conn.execute(
                    """UPDATE releases SET work_id = ?, placed_by = ?, season = ?, season_to = ?,
                                           episode_from = ?, episode_to = ?, updated_at = ?
                       WHERE id = ?""",
                    (
                        work_id,
                        placed_by,
                        where.season,
                        where.season_to,
                        where.episode_from,
                        where.episode_to,
                        stamp,
                        rid,
                    ),
                )
                report.filed.append(rid)
            await prune_empty_works(conn, sorted(previous))
        report.assigned = len(report.filed)
        return report

    async def unsort_releases(self, release_ids: Sequence[int]) -> int:
        """Send releases back to Unsorted. Their works go too, unless locked
        or still holding other releases."""
        ids = sorted(set(release_ids))
        if not ids:
            return 0
        changed = 0
        async with self.transaction() as conn:
            previous: set[int] = set()
            for chunk in _chunks(ids):
                marks = placeholders(len(chunk))
                async with conn.execute(
                    f"SELECT DISTINCT work_id FROM releases WHERE id IN ({marks}) AND work_id IS NOT NULL",
                    list(chunk),
                ) as cursor:
                    previous.update(row[0] for row in await cursor.fetchall())
                cursor = await conn.execute(
                    f"""UPDATE releases SET work_id = NULL, placed_by = '', season = NULL,
                            season_to = NULL, episode_from = NULL, episode_to = NULL, updated_at = ?
                        WHERE id IN ({marks})""",
                    (now(), *chunk),
                )
                changed += cursor.rowcount
            await prune_empty_works(conn, sorted(previous))
        return changed

    async def move_release(self, release_id: int, work_id: int) -> None:
        """File one release into a specific work by hand — for the release
        the parser put in the wrong place."""
        async with self.transaction() as conn:
            async with conn.execute(
                "SELECT work_id FROM releases WHERE id = ?", (release_id,)
            ) as cur:
                row = await cur.fetchone()
            if row is None:
                raise NotFoundError(f"no release {release_id}")
            async with conn.execute("SELECT 1 FROM works WHERE id = ?", (work_id,)) as cur:
                if await cur.fetchone() is None:
                    raise NotFoundError(f"no work {work_id}")
            await conn.execute(
                "UPDATE releases SET work_id = ?, placed_by = 'manual', updated_at = ? WHERE id = ?",
                (work_id, now(), release_id),
            )
            if row[0] is not None and row[0] != work_id:
                await prune_empty_works(conn, [row[0]])

    # ── Editing works ────────────────────────────────────────────────────

    async def _work_row(self, conn: aiosqlite.Connection, work_id: int) -> Any:
        async with conn.execute(
            "SELECT id, subcategory_id, kind, title, year FROM works WHERE id = ?", (work_id,)
        ) as cursor:
            row = await cursor.fetchone()
        if row is None:
            raise NotFoundError(f"no work {work_id}")
        return row

    async def update_work(
        self,
        work_id: int,
        *,
        title: str | None = None,
        year: int | None = None,
        subcategory: int | None = None,
    ) -> int:
        """Rename a work, correct its year, or move it to another
        subcategory of the same kind. Returns the work's id afterwards —
        different from ``work_id`` when a move merged it into an existing
        work with the same title.

        Any edit locks the work: it is never re-derived from release names,
        and it survives having no releases.
        """
        stamp = now()
        async with self.transaction() as conn:
            current = await self._work_row(conn, work_id)
            _, sub_id, kind, old_title, old_year = current

            if title is not None or year is not None:
                new_title = (title if title is not None else old_title).strip()
                new_year = year if year is not None else old_year
                if not new_title:
                    raise InvalidError("a work needs a title")
                from tm.library.parse import key_for  # see assign_releases

                key = key_for(kind, new_title, new_year)
                other = await find_work(conn, sub_id, [key])
                if other is not None and other != work_id:
                    raise DuplicateError(
                        f"another work here already has that title (work {other}); merge them instead"
                    )
                await conn.execute(
                    "UPDATE works SET title = ?, year = ?, locked = 1, updated_at = ? WHERE id = ?",
                    (new_title, new_year, stamp, work_id),
                )
                await conn.execute(
                    "INSERT OR IGNORE INTO work_aliases (work_id, work_key) VALUES (?, ?)",
                    (work_id, key),
                )

            if subcategory is not None and subcategory != sub_id:
                async with conn.execute(
                    "SELECT parent_id, name, kind FROM categories WHERE id = ?", (subcategory,)
                ) as cursor:
                    target = await cursor.fetchone()
                if target is None:
                    raise NotFoundError(f"no category {subcategory}")
                if target[0] is None:
                    raise InvalidError(
                        f"{target[1]!r} is a top-level category; content belongs to one of its "
                        "subcategories"
                    )
                if target[2] != kind:
                    raise InvalidError(
                        f"{target[1]!r} recognises titles as {target[2]}, and this work was "
                        f"recognised as {kind}; unsort its releases and file them there instead"
                    )
                existing = await find_work(conn, subcategory, await work_keys(conn, work_id))
                if existing is not None:
                    await merge_work_rows(conn, work_id, existing)
                    await conn.execute("UPDATE works SET locked = 1 WHERE id = ?", (existing,))
                    return existing
                await conn.execute(
                    "UPDATE works SET subcategory_id = ?, locked = 1, updated_at = ? WHERE id = ?",
                    (subcategory, stamp, work_id),
                )
        return work_id

    async def merge_works(self, into: int, others: Sequence[int]) -> None:
        """Fold works into one — for the same title parsed two ways. They
        must be in the same subcategory; move one first otherwise."""
        others = sorted(set(others) - {into})
        if not others:
            raise InvalidError("name at least one other work to merge")
        async with self.transaction() as conn:
            target = await self._work_row(conn, into)
            for other in others:
                row = await self._work_row(conn, other)
                if row[1] != target[1]:
                    raise InvalidError(
                        f"work {other} is in another subcategory; move it here before merging"
                    )
                await merge_work_rows(conn, other, into)
            await conn.execute("UPDATE works SET locked = 1 WHERE id = ?", (into,))

    async def set_work_ignores(self, work_id: int, overrides: dict[str, bool | None]) -> None:
        """Per-work tracker overrides on top of the category ignores: True
        ignores a tracker for this work only, False counts one the category
        ignores, None removes the override."""
        async with self.transaction() as conn:
            await self._work_row(conn, work_id)
            slugs = sorted(overrides)
            found: dict[str, int] = {}
            if slugs:
                async with conn.execute(
                    f"SELECT slug, id FROM trackers WHERE slug IN ({placeholders(len(slugs))})",
                    slugs,
                ) as cursor:
                    found = {row[0]: row[1] for row in await cursor.fetchall()}
            unknown = [s for s in slugs if s not in found]
            if unknown:
                raise InvalidError(f"unknown tracker(s): {', '.join(unknown)}")
            for slug, value in overrides.items():
                if value is None:
                    await conn.execute(
                        "DELETE FROM work_ignores WHERE work_id = ? AND tracker_id = ?",
                        (work_id, found[slug]),
                    )
                else:
                    await conn.execute(
                        """INSERT INTO work_ignores (work_id, tracker_id, ignored) VALUES (?, ?, ?)
                           ON CONFLICT(work_id, tracker_id) DO UPDATE SET ignored = excluded.ignored""",
                        (work_id, found[slug], 1 if value else 0),
                    )

    # ── Reading releases ─────────────────────────────────────────────────

    async def unsorted_releases(self, f: UnsortedFilter) -> UnsortedPage:
        """Held releases not filed yet: the triage list. Catalogue-only
        releases are not listed — there is nothing on the instances to
        file, and the import files them itself."""
        where, args = self._unsorted_where(f)
        page = UnsortedPage()
        page.total = int(
            await self.fetch_value(f"SELECT COUNT(*) FROM releases r WHERE {where}", args, 0)
        )
        limit = f.limit if 0 < f.limit <= 500 else 100
        sql = f"SELECT r.id FROM releases r WHERE {where}"
        query_args = list(args)
        if f.cursor:
            name, rid = _decode_cursor(f.cursor)
            sql += " AND (r.name > ? OR (r.name = ? AND r.id > ?))"
            query_args += [name, name, rid]
        sql += " ORDER BY r.name, r.id LIMIT ?"
        query_args.append(limit + 1)
        ids = [row[0] for row in await self.fetch_all(sql, query_args)]
        more = len(ids) > limit
        page.items = await self.releases_by_id(ids[:limit])
        if more and page.items:
            last = page.items[-1]
            page.next_cursor = _encode_cursor(last.name, last.id)
        return page

    async def unsorted_ids(self, f: UnsortedFilter) -> list[int]:
        """Every release a filter selects, for filing by filter."""
        where, args = self._unsorted_where(f)
        rows = await self.fetch_all(
            f"SELECT r.id FROM releases r WHERE {where} ORDER BY r.id LIMIT ?",
            [*args, MAX_BY_FILTER + 1],
        )
        if len(rows) > MAX_BY_FILTER:
            raise InvalidError(
                f"the filter selects more than {MAX_BY_FILTER} releases; narrow it first"
            )
        return [row[0] for row in rows]

    @staticmethod
    def _unsorted_where(f: UnsortedFilter) -> tuple[str, list[Any]]:
        held = ["h.release_id = r.id"]
        args: list[Any] = []
        if f.qbit == "-":
            held.append("t.category = ''")
        elif f.qbit:
            held.append("t.category = ?")
            args.append(f.qbit)
        if f.instance:
            held.append("t.instance_id = ?")
            args.append(f.instance)
        if f.tracker == "-":
            held.append("t.tracker_id IS NULL")
        elif f.tracker:
            held.append("t.tracker_id = (SELECT id FROM trackers WHERE slug = ?)")
            args.append(f.tracker)
        where = (
            "r.work_id IS NULL AND EXISTS (SELECT 1 FROM release_hashes h "
            "JOIN torrents t ON t.infohash = h.infohash WHERE " + " AND ".join(held) + ")"
        )
        if f.query.strip():
            where += " AND r.name LIKE ?"
            args.append(f"%{f.query.strip()}%")
        return where, args

    async def releases_by_id(self, ids: Sequence[int]) -> list[LibraryRelease]:
        """Releases with their held copies, in the order given."""
        if not ids:
            return []
        rows: list[Any] = []
        for chunk in _chunks(list(ids)):
            rows += await self.fetch_all(
                f"""SELECT id, name, size, file_count, origin, placed_by, COALESCE(work_id, 0),
                           season, season_to, episode_from, episode_to
                    FROM releases WHERE id IN ({placeholders(len(chunk))})""",
                list(chunk),
            )
        by_id = {
            row[0]: LibraryRelease(
                id=row[0],
                name=row[1],
                size=row[2],
                file_count=row[3],
                origin=row[4],
                placed_by=row[5],
                work=row[6],
                season=row[7],
                season_to=row[8],
                episode_from=row[9],
                episode_to=row[10],
            )
            for row in rows
        }
        await self._attach_held(list(by_id.values()))
        return [by_id[i] for i in ids if i in by_id]

    async def _attach_held(self, releases: list[LibraryRelease]) -> None:
        if not releases:
            return
        index = {r.id: r for r in releases}
        for chunk in _chunks(list(index)):
            for rid, instance, instance_name, infohash, category, tracker in await self.fetch_all(
                f"""SELECT h.release_id, t.instance_id, i.name, t.infohash, t.category,
                           COALESCE(k.slug, '')
                    FROM release_hashes h
                    JOIN torrents t ON t.infohash = h.infohash
                    JOIN instances i ON i.id = t.instance_id
                    LEFT JOIN trackers k ON k.id = t.tracker_id
                    WHERE h.release_id IN ({placeholders(len(chunk))})
                    ORDER BY i.name""",
                list(chunk),
            ):
                index[rid].held.append(
                    HeldCopy(
                        instance=instance,
                        instance_name=instance_name,
                        hash=infohash,
                        category=category,
                        tracker=tracker,
                    )
                )
        mismatched = {wb.ref.hash for wb in await self.qbit_mismatches(release_ids=list(index))}
        for release in releases:
            release.qbit_mismatch = any(copy.hash in mismatched for copy in release.held)

    # ── qBittorrent write-back ───────────────────────────────────────────

    async def qbit_mismatches(
        self, *, subcategory: int = 0, release_ids: Sequence[int] | None = None
    ) -> list[WriteBack]:
        """Held torrents filed in a subcategory whose qBittorrent category
        is none of that subcategory's names, while it has a primary to
        apply. Scoped to one subcategory, or to some releases."""
        scope = ""
        args: list[Any] = []
        if subcategory:
            scope += " AND w.subcategory_id = ?"
            args.append(subcategory)
        if release_ids is not None:
            if not release_ids:
                return []
            if len(release_ids) > CHUNK:
                out: list[WriteBack] = []
                for chunk in _chunks(list(release_ids)):
                    out += await self.qbit_mismatches(subcategory=subcategory, release_ids=chunk)
                return out
            scope += f" AND r.id IN ({placeholders(len(release_ids))})"
            args += list(release_ids)
        rows = await self.fetch_all(
            f"""SELECT t.instance_id, t.infohash, t.category, p.qbit_category
                    FROM releases r
                    JOIN works w ON w.id = r.work_id
                    JOIN category_qbit p ON p.subcategory_id = w.subcategory_id AND p.is_primary = 1
                    JOIN release_hashes h ON h.release_id = r.id
                    JOIN torrents t ON t.infohash = h.infohash
                    WHERE NOT EXISTS (SELECT 1 FROM category_qbit q
                                      WHERE q.subcategory_id = w.subcategory_id
                                        AND q.qbit_category = t.category){scope}
                    ORDER BY t.instance_id, t.infohash""",
            args,
        )
        return [
            WriteBack(ref=TorrentRef(instance=row[0], hash=row[1]), current=row[2], target=row[3])
            for row in rows
        ]
