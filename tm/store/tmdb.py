"""TMDB: the key, and what the lookups found.

Optional throughout, like Prowlarr: with no key the library works the same,
titles are simply the ones parsed from release names.
"""

from __future__ import annotations

from collections import Counter
from collections.abc import Sequence
from dataclasses import dataclass
from typing import Any

from tm import secret
from tm.store.base import InvalidError, NotFoundError, StoreBase, StoreError, now, placeholders

__all__ = ["TMDB_KINDS", "TmdbCandidate", "TmdbConfig", "TmdbQueries", "TmdbTarget"]

#: The work kinds TMDB describes. Music and books are elsewhere, and XXX
#: Movies is generic because TMDB leaves adult titles out.
TMDB_KINDS = ("movie", "series")
TMDB_TYPES = ("movie", "tv")
#: After a lookup fails for a reason that may pass — TMDB down, a timeout —
#: the work waits this long before it is tried again, so one title that
#: keeps failing cannot keep a pass busy.
RETRY_AFTER = 6 * 3600


@dataclass(slots=True)
class TmdbConfig:
    #: Never serialised: it is replayed to TMDB, not shown.
    api_key: str = ""
    language: str = "fr-FR"
    enabled: bool = True
    undecryptable: bool = False

    def as_json(self) -> dict[str, Any]:
        return {
            "configured": True,
            "language": self.language,
            "enabled": self.enabled,
            "api_key_set": bool(self.api_key) or self.undecryptable,
            "undecryptable": self.undecryptable,
        }


@dataclass(slots=True)
class TmdbCandidate:
    tmdb_id: int
    tmdb_type: str
    title: str
    year: int = 0
    overview: str = ""
    poster_path: str = ""
    original_title: str = ""
    popularity: float = 0.0

    def as_json(self) -> dict[str, Any]:
        return {
            "tmdb_id": self.tmdb_id,
            "tmdb_type": self.tmdb_type,
            "title": self.title,
            "year": self.year,
            "overview": self.overview,
            "poster_path": self.poster_path,
        }


@dataclass(slots=True)
class TmdbTarget:
    """A work waiting for a lookup."""

    id: int
    kind: str
    title: str
    year: int
    tmdb_id: int
    tmdb_type: str
    locked: bool


class TmdbQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    # ── The key ──────────────────────────────────────────────────────────

    async def get_tmdb(self) -> TmdbConfig:
        row = await self.fetch_one("SELECT api_key_enc, language, enabled FROM tmdb WHERE id = 1")
        if row is None:
            raise NotFoundError("TMDB is not configured")
        cfg = TmdbConfig(language=row[1], enabled=bool(row[2]))
        if self.box is not None and row[0]:
            try:
                cfg.api_key = self.box.open(row[0], secret.ad("tmdb", 1))
            except secret.UndecryptableError:
                cfg.undecryptable = True
        return cfg

    async def set_tmdb(
        self, *, api_key: str = "", language: str | None = None, enabled: bool | None = None
    ) -> TmdbConfig:
        """Store the configuration. An empty key keeps the stored one, so the
        UI never has to round-trip the secret."""
        if self.box is None:
            raise StoreError("store: no encryption key available")
        try:
            current = await self.get_tmdb()
        except NotFoundError:
            current = None
        if current is None and not api_key:
            raise InvalidError("an API key is needed the first time")
        sealed = (
            self.box.seal(api_key, secret.ad("tmdb", 1))
            if api_key
            else await self.fetch_value("SELECT api_key_enc FROM tmdb WHERE id = 1")
        )
        await self.execute(
            """INSERT INTO tmdb (id, api_key_enc, language, enabled, updated_at) VALUES (1, ?, ?, ?, ?)
               ON CONFLICT(id) DO UPDATE SET api_key_enc = excluded.api_key_enc,
                 language = excluded.language, enabled = excluded.enabled,
                 updated_at = excluded.updated_at""",
            (
                sealed,
                language or (current.language if current else "fr-FR"),
                1
                if (enabled if enabled is not None else (current.enabled if current else True))
                else 0,
                now(),
            ),
        )
        return await self.get_tmdb()

    async def clear_tmdb(self) -> None:
        await self.execute("DELETE FROM tmdb WHERE id = 1")

    # ── What needs looking up ────────────────────────────────────────────

    async def tmdb_targets(self, limit: int) -> list[TmdbTarget]:
        """Works not looked up yet. Those with an id already — from an
        import — come first: they need one request, not a search."""
        rows = await self.fetch_all(
            f"""SELECT id, kind, title, year, tmdb_id, tmdb_type, locked FROM works
                WHERE tmdb_state = '' AND kind IN ({placeholders(len(TMDB_KINDS))})
                  AND tmdb_checked_at <= ?
                ORDER BY tmdb_id = 0, id LIMIT ?""",
            (*TMDB_KINDS, now() - RETRY_AFTER, limit),
        )
        return [
            TmdbTarget(
                id=r[0],
                kind=r[1],
                title=r[2],
                year=r[3],
                tmdb_id=r[4],
                tmdb_type=r[5],
                locked=bool(r[6]),
            )
            for r in rows
        ]

    async def tmdb_backlog(self) -> dict[str, int]:
        rows = await self.fetch_all(
            f"""SELECT tmdb_state, COUNT(*) FROM works
                WHERE kind IN ({placeholders(len(TMDB_KINDS))}) GROUP BY tmdb_state""",
            TMDB_KINDS,
        )
        out = {"pending": 0, "matched": 0, "ambiguous": 0, "none": 0}
        for state, count in rows:
            out[state or "pending"] = count
        return out

    async def seed_tmdb(self, release_ids: dict[int, tuple[int, str]]) -> int:
        """Give works an id an import knew, where they have none. A work
        whose releases disagree takes the id most of them name."""
        if not release_ids:
            return 0
        votes: dict[int, Counter[tuple[int, str]]] = {}
        ids = list(release_ids)
        for start in range(0, len(ids), 900):
            chunk = ids[start : start + 900]
            for rid, work in await self.fetch_all(
                f"""SELECT id, work_id FROM releases
                    WHERE id IN ({placeholders(len(chunk))}) AND work_id IS NOT NULL""",
                chunk,
            ):
                votes.setdefault(work, Counter())[release_ids[rid]] += 1
        seeded = 0
        async with self.transaction() as conn:
            for work, counter in votes.items():
                (tmdb_id, tmdb_type), _ = counter.most_common(1)[0]
                cursor = await conn.execute(
                    """UPDATE works SET tmdb_id = ?, tmdb_type = ?, tmdb_state = '', updated_at = ?
                       WHERE id = ? AND tmdb_id = 0 AND tmdb_state = ''""",
                    (tmdb_id, tmdb_type, now(), work),
                )
                seeded += cursor.rowcount
        return seeded

    # ── Recording what was found ─────────────────────────────────────────

    async def apply_tmdb(
        self, work_id: int, match: TmdbCandidate, *, override_lock: bool = False
    ) -> None:
        """Record a match. The title becomes TMDB's unless the work was
        edited by hand — or, with ``override_lock``, even then, for a match
        a person picked. Either way the work keeps answering to its old
        keys, so releases parsed from names still find it."""
        if match.tmdb_type not in TMDB_TYPES:
            raise InvalidError(f"unknown TMDB type {match.tmdb_type!r}")
        from tm.library.parse import key_for  # the parser imports the content package

        async with self.transaction() as conn:
            async with conn.execute(
                "SELECT kind, locked FROM works WHERE id = ?", (work_id,)
            ) as cur:
                row = await cur.fetchone()
            if row is None:
                raise NotFoundError(f"no work {work_id}")
            kind, locked = row[0], bool(row[1])
            await conn.execute(
                """UPDATE works SET tmdb_id = ?, tmdb_type = ?, tmdb_state = 'matched',
                     tmdb_checked_at = ?, overview = ?, poster_path = ?, updated_at = ?
                   WHERE id = ?""",
                (
                    match.tmdb_id,
                    match.tmdb_type,
                    now(),
                    match.overview,
                    match.poster_path,
                    now(),
                    work_id,
                ),
            )
            if match.title and (override_lock or not locked):
                await conn.execute(
                    "UPDATE works SET title = ?, year = CASE WHEN ? > 0 THEN ? ELSE year END WHERE id = ?",
                    (match.title, match.year, match.year, work_id),
                )
                await conn.execute(
                    "INSERT OR IGNORE INTO work_aliases (work_id, work_key) VALUES (?, ?)",
                    (work_id, key_for(kind, match.title, match.year)),
                )
            await conn.execute("DELETE FROM tmdb_candidates WHERE work_id = ?", (work_id,))

    async def set_tmdb_candidates(self, work_id: int, candidates: Sequence[TmdbCandidate]) -> None:
        """Keep search results that were not a confident match, for a
        person to pick from. None at all is a state too: "none"."""
        async with self.transaction() as conn:
            await conn.execute("DELETE FROM tmdb_candidates WHERE work_id = ?", (work_id,))
            await conn.executemany(
                """INSERT INTO tmdb_candidates (work_id, rank, tmdb_id, tmdb_type, title, year,
                                                overview, poster_path)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?)""",
                [
                    (
                        work_id,
                        rank,
                        c.tmdb_id,
                        c.tmdb_type,
                        c.title,
                        c.year,
                        c.overview,
                        c.poster_path,
                    )
                    for rank, c in enumerate(candidates)
                ],
            )
            await conn.execute(
                "UPDATE works SET tmdb_state = ?, tmdb_checked_at = ? WHERE id = ?",
                ("ambiguous" if candidates else "none", now(), work_id),
            )

    async def tmdb_candidates(self, work_id: int) -> list[TmdbCandidate]:
        rows = await self.fetch_all(
            """SELECT tmdb_id, tmdb_type, title, year, overview, poster_path FROM tmdb_candidates
               WHERE work_id = ? ORDER BY rank""",
            (work_id,),
        )
        return [TmdbCandidate(*row) for row in rows]

    async def forget_tmdb_id(self, work_id: int) -> None:
        """Drop an id TMDB no longer has, so the work is searched for by its
        title instead — an import's id can be one TMDB has since deleted or
        merged into another."""
        await self.execute("UPDATE works SET tmdb_id = 0, tmdb_type = '' WHERE id = ?", (work_id,))

    async def tmdb_failed(self, work_id: int) -> None:
        """Note a lookup that failed for a reason that may pass; the work is
        skipped until RETRY_AFTER has gone by."""
        await self.execute(
            "UPDATE works SET tmdb_checked_at = ? WHERE id = ? AND tmdb_state = ''",
            (now(), work_id),
        )

    async def reset_tmdb(self, work_id: int) -> None:
        """Look this work up again at the next pass."""
        await self.execute(
            """UPDATE works SET tmdb_state = '', tmdb_id = 0, tmdb_type = '', tmdb_checked_at = 0
               WHERE id = ?""",
            (work_id,),
        )

    async def poster_path(self, work_id: int) -> str:
        path = await self.fetch_value("SELECT poster_path FROM works WHERE id = ?", (work_id,))
        if path is None:
            raise NotFoundError(f"no work {work_id}")
        return str(path)
