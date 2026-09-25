"""The library: categories, subcategories, works and releases.

Content hangs off a subcategory or off nothing (Unsorted). Top-level
categories are containers, and every write here checks that before SQL is
reached, so the caller gets a sentence rather than a trigger's message. The
schema enforces the same rules for writes that do not come through here.
"""

from __future__ import annotations

import re
import sqlite3
from typing import Any

import aiosqlite

from tm.models import (
    KINDS,
    TRACKER_STATES,
    TRACKER_UNSET,
    LibraryCategory,
    QbitCategoryUse,
    QbitMapping,
    TrackerSubcategory,
)
from tm.store.base import (
    DuplicateError,
    InvalidError,
    NotFoundError,
    StoreBase,
    is_unique_violation,
    now,
    placeholders,
)
from tm.store.releases import find_work, merge_work_rows, work_keys

__all__ = ["UNSORTED", "LibraryQueries", "slugify"]

#: The ``move_to`` that sends a deleted subcategory's content back to
#: Unsorted rather than into another subcategory.
UNSORTED = "unsorted"

#: Library URLs are /library/<category>/<subcategory>, and these two words
#: are pages of their own there: /library/work/<id> and /library/unsorted.
RESERVED_TOP_SLUGS = frozenset({"work", "unsorted"})


def slugify(name: str) -> str:
    """A URL segment from a display name: ``Shows & Concerts`` →
    ``shows-and-concerts``."""
    return re.sub(r"[^a-z0-9]+", "-", name.lower().replace("&", " and ")).strip("-")


def _translate(err: sqlite3.IntegrityError, what: str) -> Exception:
    """Turn a constraint failure into the error a caller can act on.

    A trigger's RAISE arrives as an IntegrityError carrying the trigger's own
    sentence, which is already written for a reader.
    """
    if is_unique_violation(err):
        return DuplicateError(f"{what} already exists")
    return InvalidError(str(err))


class LibraryQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    # ── Reading the tree ─────────────────────────────────────────────────

    async def category_tree(self) -> list[LibraryCategory]:
        """Every category with its subcategories, in display order.

        Four queries for the whole tree rather than a query per category:
        the home page reads this on every visit.
        """
        rows = await self.fetch_all(
            """SELECT id, COALESCE(parent_id, 0), name, slug, position, kind
               FROM categories ORDER BY position, name"""
        )
        counts = {
            row[0]: (row[1], row[2])
            for row in await self.fetch_all(
                """SELECT w.subcategory_id, COUNT(DISTINCT w.id), COUNT(r.id)
                   FROM works w LEFT JOIN releases r ON r.work_id = w.id
                   GROUP BY w.subcategory_id"""
            )
        }
        qbit: dict[int, list[QbitMapping]] = {}
        for name, sub, primary in await self.fetch_all(
            """SELECT qbit_category, subcategory_id, is_primary FROM category_qbit
               ORDER BY is_primary DESC, qbit_category"""
        ):
            qbit.setdefault(sub, []).append(QbitMapping(name=name, primary=bool(primary)))

        by_id: dict[int, LibraryCategory] = {}
        tops: list[LibraryCategory] = []
        # Parents sort before their children only by accident of id order,
        # so build every node first and attach afterwards.
        for cid, parent, name, slug, position, kind in rows:
            works, releases = counts.get(cid, (0, 0))
            by_id[cid] = LibraryCategory(
                id=cid,
                parent=parent,
                name=name,
                slug=slug,
                position=position,
                kind=kind,
                works=works,
                releases=releases,
                qbit=qbit.get(cid, []),
            )
        for node in by_id.values():
            if node.parent:
                parent_node = by_id[node.parent]
                node.path = f"{parent_node.slug}/{node.slug}"
                parent_node.children.append(node)
                parent_node.works += node.works
                parent_node.releases += node.releases
            else:
                node.path = node.slug
                tops.append(node)
        return tops

    async def get_category(self, category_id: int) -> LibraryCategory:
        for top in await self.category_tree():
            if top.id == category_id:
                return top
            for child in top.children:
                if child.id == category_id:
                    return child
        raise NotFoundError(f"no category {category_id}")

    async def resolve_category(self, ref: str) -> LibraryCategory:
        """Find a category by id, by slug (top level), or by
        ``category/subcategory`` path — the forms the CLI accepts."""
        ref = ref.strip().strip("/")
        if ref.isdigit():
            return await self.get_category(int(ref))
        for top in await self.category_tree():
            if top.path == ref:
                return top
            for child in top.children:
                if child.path == ref:
                    return child
        raise NotFoundError(f"no category {ref!r}")

    async def _subcategory_row(self, conn: aiosqlite.Connection, sub_id: int) -> tuple[Any, ...]:
        """The (id, parent, name, kind) of a subcategory, or a sentence
        explaining why ``sub_id`` is not one."""
        async with conn.execute(
            "SELECT id, parent_id, name, kind FROM categories WHERE id = ?", (sub_id,)
        ) as cursor:
            row = await cursor.fetchone()
        if row is None:
            raise NotFoundError(f"no category {sub_id}")
        if row[1] is None:
            raise InvalidError(
                f"{row[2]!r} is a top-level category; content belongs to one of its subcategories"
            )
        return tuple(row)

    # ── Creating and editing ─────────────────────────────────────────────

    async def create_category(
        self, name: str, *, parent: int = 0, kind: str = "", slug: str = "", position: int = -1
    ) -> LibraryCategory:
        """Add a category (``parent`` 0) or a subcategory.

        A subcategory needs a kind, because the kind is how its titles are
        recognised; a top-level category must not have one.
        """
        name = name.strip()
        if not name:
            raise InvalidError("a category needs a name")
        slug = slugify(slug or name)
        if not slug:
            raise InvalidError(f"{name!r} has no characters usable in a URL; give it a slug")
        if parent:
            kind = kind or "generic"
            if kind not in KINDS:
                raise InvalidError(f"unknown kind {kind!r}; expected one of {', '.join(KINDS)}")
        elif kind:
            raise InvalidError("a top-level category holds no content, so it has no kind")
        elif slug in RESERVED_TOP_SLUGS:
            raise InvalidError(f"{slug!r} is reserved for a library page; choose another slug")

        stamp = now()
        try:
            async with self.transaction() as conn:
                if parent:
                    async with conn.execute(
                        "SELECT parent_id, name FROM categories WHERE id = ?", (parent,)
                    ) as cursor:
                        row = await cursor.fetchone()
                    if row is None:
                        raise NotFoundError(f"no category {parent}")
                    if row[0] is not None:
                        raise InvalidError(
                            f"{row[1]!r} is a subcategory; subcategories cannot contain others"
                        )
                if position < 0:
                    async with conn.execute(
                        "SELECT COALESCE(MAX(position), -1) + 1 FROM categories WHERE parent_id IS ?",
                        (parent or None,),
                    ) as cursor:
                        next_row = await cursor.fetchone()
                    position = next_row[0] if next_row is not None else 0
                cursor = await conn.execute(
                    """INSERT INTO categories (parent_id, name, slug, position, kind, created_at, updated_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?)""",
                    (parent or None, name, slug, position, kind, stamp, stamp),
                )
                new_id = cursor.lastrowid
        except sqlite3.IntegrityError as err:
            raise _translate(err, f"a category with the slug {slug!r} here") from err
        assert new_id is not None
        return await self.get_category(new_id)

    async def update_category(
        self,
        category_id: int,
        *,
        name: str | None = None,
        slug: str | None = None,
        position: int | None = None,
        kind: str | None = None,
        parent: int | None = None,
    ) -> LibraryCategory:
        """Change a category. Omitted fields are left alone.

        Moving a subcategory under another parent takes its content with it.
        Changing a subcategory's kind is refused while it holds works: their
        titles were recognised under the old kind, and silently keeping them
        would leave a Series row that is really a movie.
        """
        current = await self.get_category(category_id)
        new_parent = current.parent if parent is None else parent
        new_kind = current.kind if kind is None else kind

        if new_parent and not current.parent and current.children:
            raise InvalidError(
                f"{current.name!r} has subcategories, so it cannot become one itself"
            )
        if not new_parent and current.parent:
            # Promoting a subcategory: it must not hold anything a
            # top-level category cannot.
            if current.works:
                raise InvalidError(
                    f"{current.name!r} holds {current.works} works; move them before making it "
                    "top-level"
                )
            if current.qbit:
                raise InvalidError(
                    f"{current.name!r} has qBittorrent mappings; remove them before making it "
                    "top-level"
                )
            new_kind = ""
        if new_parent:
            new_kind = new_kind or "generic"
            if new_kind not in KINDS:
                raise InvalidError(f"unknown kind {new_kind!r}; expected one of {', '.join(KINDS)}")
            if current.parent and new_kind != current.kind and current.works:
                raise InvalidError(
                    f"{current.name!r} holds {current.works} works recognised as "
                    f"{current.kind}; move them out before changing its kind"
                )
        elif kind:
            raise InvalidError("a top-level category holds no content, so it has no kind")

        fields: dict[str, Any] = {
            "parent_id": new_parent or None,
            "kind": new_kind,
            "updated_at": now(),
        }
        if name is not None:
            if not name.strip():
                raise InvalidError("a category needs a name")
            fields["name"] = name.strip()
        if slug is not None:
            fields["slug"] = slugify(slug)
            if not fields["slug"]:
                raise InvalidError(f"{slug!r} has no characters usable in a URL")
        if position is not None:
            fields["position"] = position

        final_slug = fields.get("slug", current.slug)
        if not new_parent and final_slug in RESERVED_TOP_SLUGS:
            raise InvalidError(
                f"{final_slug!r} is reserved for a library page; choose another slug"
            )

        assignments = ", ".join(f"{column} = ?" for column in fields)
        try:
            async with self.transaction() as conn:
                if new_parent and new_parent != current.parent:
                    async with conn.execute(
                        "SELECT parent_id, name FROM categories WHERE id = ?", (new_parent,)
                    ) as cursor:
                        row = await cursor.fetchone()
                    if row is None:
                        raise NotFoundError(f"no category {new_parent}")
                    if row[0] is not None:
                        raise InvalidError(
                            f"{row[1]!r} is a subcategory; subcategories cannot contain others"
                        )
                await conn.execute(
                    f"UPDATE categories SET {assignments} WHERE id = ?",
                    [*fields.values(), category_id],
                )
        except sqlite3.IntegrityError as err:
            raise _translate(err, "a category with that slug here") from err
        return await self.get_category(category_id)

    async def delete_category(self, category_id: int, *, move_to: str = "") -> None:
        """Remove a category.

        Nothing is dropped silently. A top-level category must be emptied of
        subcategories first. A subcategory holding works needs ``move_to``:
        another subcategory's id, or ``unsorted``. Works moving into a
        subcategory that already has the same title are merged into it.
        """
        current = await self.get_category(category_id)
        if not current.parent:
            if current.children:
                raise InvalidError(
                    f"{current.name!r} has {len(current.children)} subcategories; move or delete "
                    "them first"
                )
            await self.execute("DELETE FROM categories WHERE id = ?", (category_id,))
            return

        if current.works and not move_to:
            raise InvalidError(
                f"{current.name!r} holds {current.works} works; say where they go — another "
                f"subcategory, or {UNSORTED!r}"
            )

        async with self.transaction() as conn:
            if current.works and move_to == UNSORTED:
                await self._unsort_works(
                    conn, "SELECT id FROM works WHERE subcategory_id = ?", (category_id,)
                )
            elif current.works:
                if not move_to.isdigit():
                    raise InvalidError(
                        f"move_to must be a subcategory id or {UNSORTED!r}, not {move_to!r}"
                    )
                target = await self._subcategory_row(conn, int(move_to))
                if target[0] == category_id:
                    raise InvalidError("cannot move a subcategory's works into itself")
                if target[3] != current.kind:
                    raise InvalidError(
                        f"{target[2]!r} recognises titles as {target[3]} and {current.name!r} as "
                        f"{current.kind}; move the works to Unsorted and re-sort them instead"
                    )
                await self._move_works(conn, category_id, target[0])
            await conn.execute("DELETE FROM categories WHERE id = ?", (category_id,))

    async def _unsort_works(
        self, conn: aiosqlite.Connection, work_ids_sql: str, args: tuple[Any, ...]
    ) -> None:
        """Send works' releases to Unsorted and delete the works."""
        await conn.execute(
            f"""UPDATE releases SET work_id = NULL, placed_by = '', updated_at = ?
                WHERE work_id IN ({work_ids_sql})""",
            (now(), *args),
        )
        await conn.execute(f"DELETE FROM works WHERE id IN ({work_ids_sql})", args)

    async def _move_works(self, conn: aiosqlite.Connection, source: int, target: int) -> None:
        """Move every work from one subcategory to another of the same kind.
        A work answering to a key the target already has — its own title,
        or one it had before a rename or a merge — is merged into that one."""
        async with conn.execute(
            "SELECT id FROM works WHERE subcategory_id = ? ORDER BY id", (source,)
        ) as cursor:
            moving = [row[0] for row in await cursor.fetchall()]
        stamp = now()
        for work_id in moving:
            existing = await find_work(conn, target, await work_keys(conn, work_id))
            if existing is not None:
                await merge_work_rows(conn, work_id, existing)
            else:
                await conn.execute(
                    "UPDATE works SET subcategory_id = ?, updated_at = ? WHERE id = ?",
                    (target, stamp, work_id),
                )

    # ── Which subcategories a tracker takes ──────────────────────────────

    async def tracker_subcategories(self, tracker_id: int) -> list[TrackerSubcategory]:
        """Every subcategory, with this tracker's answer for it — "unset"
        where there is none — in the tree's display order."""
        states = {
            row[0]: row[1]
            for row in await self.fetch_all(
                "SELECT subcategory_id, state FROM tracker_subcategories WHERE tracker_id = ?",
                (tracker_id,),
            )
        }
        return [
            TrackerSubcategory(
                id=child.id,
                name=child.name,
                path=child.path,
                kind=child.kind,
                category=top.name,
                state=states.get(child.id, TRACKER_UNSET),
            )
            for top in await self.category_tree()
            for child in top.children
        ]

    async def set_tracker_subcategories(
        self, tracker_id: int, states: dict[int, str]
    ) -> list[TrackerSubcategory]:
        """Set a tracker's answer for some subcategories; the others keep
        theirs. "unset" removes an answer."""
        bad = sorted({s for s in states.values() if s not in TRACKER_STATES})
        if bad:
            raise InvalidError(
                f"unknown state(s) {', '.join(map(repr, bad))}; expected one of "
                f"{', '.join(TRACKER_STATES)}"
            )
        async with self.transaction() as conn:
            async with conn.execute("SELECT 1 FROM trackers WHERE id = ?", (tracker_id,)) as cur:
                if await cur.fetchone() is None:
                    raise NotFoundError(f"no tracker {tracker_id}")
            for sub_id in states:
                await self._subcategory_row(conn, sub_id)
            for sub_id, state in states.items():
                if state == TRACKER_UNSET:
                    await conn.execute(
                        """DELETE FROM tracker_subcategories
                           WHERE tracker_id = ? AND subcategory_id = ?""",
                        (tracker_id, sub_id),
                    )
                else:
                    await conn.execute(
                        """INSERT INTO tracker_subcategories (tracker_id, subcategory_id, state)
                           VALUES (?, ?, ?)
                           ON CONFLICT(tracker_id, subcategory_id) DO UPDATE SET state = excluded.state""",
                        (tracker_id, sub_id, state),
                    )
        return await self.tracker_subcategories(tracker_id)

    # ── qBittorrent mapping ──────────────────────────────────────────────

    async def set_category_qbit(
        self, sub_id: int, primary: str, aliases: list[str]
    ) -> LibraryCategory:
        """Replace a subcategory's qBittorrent names: one primary (or none)
        and any number of aliases."""
        primary = primary.strip()
        names = [primary] if primary else []
        names += sorted({a.strip() for a in aliases if a.strip() and a.strip() != primary})
        async with self.transaction() as conn:
            await self._subcategory_row(conn, sub_id)
            await self._refuse_taken(conn, sub_id, names)
            await conn.execute("DELETE FROM category_qbit WHERE subcategory_id = ?", (sub_id,))
            await conn.executemany(
                """INSERT INTO category_qbit (qbit_category, subcategory_id, is_primary)
                   VALUES (?, ?, ?)""",
                [(n, sub_id, 1 if n == primary else 0) for n in names],
            )
        return await self.get_category(sub_id)

    async def map_qbit(self, sub_id: int, name: str, *, primary: bool = False) -> LibraryCategory:
        """Add one qBittorrent name to a subcategory. Marking it primary
        demotes the subcategory's previous primary to an alias."""
        name = name.strip()
        if not name:
            raise InvalidError("a qBittorrent category needs a name")
        async with self.transaction() as conn:
            await self._subcategory_row(conn, sub_id)
            await self._refuse_taken(conn, sub_id, [name])
            if primary:
                await conn.execute(
                    "UPDATE category_qbit SET is_primary = 0 WHERE subcategory_id = ?", (sub_id,)
                )
            await conn.execute(
                """INSERT INTO category_qbit (qbit_category, subcategory_id, is_primary)
                   VALUES (?, ?, ?)
                   ON CONFLICT(qbit_category) DO UPDATE SET is_primary = excluded.is_primary""",
                (name, sub_id, 1 if primary else 0),
            )
        return await self.get_category(sub_id)

    async def unmap_qbit(self, name: str) -> None:
        if not await self.execute("DELETE FROM category_qbit WHERE qbit_category = ?", (name,)):
            raise NotFoundError(f"qBittorrent category {name!r} is not mapped")

    async def _refuse_taken(
        self, conn: aiosqlite.Connection, sub_id: int, names: list[str]
    ) -> None:
        """A qBittorrent name maps to one subcategory. Say which one owns it,
        rather than letting the primary key fail."""
        if not names:
            return
        async with conn.execute(
            f"""SELECT q.qbit_category, p.slug || '/' || c.slug FROM category_qbit q
                JOIN categories c ON c.id = q.subcategory_id
                JOIN categories p ON p.id = c.parent_id
                WHERE q.qbit_category IN ({placeholders(len(names))}) AND q.subcategory_id != ?""",
            (*names, sub_id),
        ) as cursor:
            taken = list(await cursor.fetchall())
        if taken:
            owners = ", ".join(f"{name!r} is mapped to {path}" for name, path in taken)
            raise DuplicateError(owners)

    async def qbit_categories_in_use(self) -> list[QbitCategoryUse]:
        """The qBittorrent category names on the instances, with what each
        maps to — the admin's list of names still to map."""
        rows = await self.fetch_all(
            """SELECT t.category, COUNT(*), COALESCE(q.subcategory_id, 0),
                      COALESCE(p.slug || '/' || c.slug, '')
               FROM torrents t
               LEFT JOIN category_qbit q ON q.qbit_category = t.category
               LEFT JOIN categories c ON c.id = q.subcategory_id
               LEFT JOIN categories p ON p.id = c.parent_id
               WHERE t.category != ''
               GROUP BY t.category
               ORDER BY COUNT(*) DESC, t.category"""
        )
        return [
            QbitCategoryUse(name=name, torrents=count, subcategory=sub, path=path)
            for name, count, sub, path in rows
        ]
