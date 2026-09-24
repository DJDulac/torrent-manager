"""The library: categories and subcategories, the qBittorrent mapping, and
the works and releases filed under them. See docs/library.md."""

from __future__ import annotations

from typing import Annotated, Any

from fastapi import APIRouter, Depends
from pydantic import Field

from tm.api.deps import Deps, deps_of, require_csrf, require_session
from tm.api.routes import Body, items

__all__ = ["read", "write"]

DepsDep = Annotated[Deps, Depends(deps_of)]

read = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session)])
write = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session), Depends(require_csrf)])


# ── Categories ───────────────────────────────────────────────────────────


@read.get("/library/categories")
async def list_categories(deps: DepsDep) -> dict[str, Any]:
    """The whole tree, with work and release counts. Small enough — tens of
    rows — that the home page and the admin both take all of it."""
    return items([c.model_dump() for c in await deps.store.category_tree()])


class CategoryBody(Body):
    name: str
    # 0 for a top-level category.
    parent: int = 0
    kind: str = ""
    slug: str = ""
    position: int = -1


@write.post("/library/categories", status_code=201)
async def create_category(body: CategoryBody, deps: DepsDep) -> dict[str, Any]:
    created = await deps.store.create_category(
        body.name, parent=body.parent, kind=body.kind, slug=body.slug, position=body.position
    )
    return created.model_dump()


class CategoryPatch(Body):
    # Every field optional: an omitted one is left alone.
    name: str | None = None
    slug: str | None = None
    position: int | None = None
    kind: str | None = None
    parent: int | None = None


@write.put("/library/categories/{category_id}")
async def update_category(category_id: int, body: CategoryPatch, deps: DepsDep) -> dict[str, Any]:
    updated = await deps.store.update_category(
        category_id,
        name=body.name,
        slug=body.slug,
        position=body.position,
        kind=body.kind,
        parent=body.parent,
    )
    return updated.model_dump()


@write.delete("/library/categories/{category_id}")
async def delete_category(category_id: int, deps: DepsDep, move_to: str = "") -> dict[str, bool]:
    """``?move_to=`` is another subcategory's id, or ``unsorted``. Required
    when the subcategory holds works: nothing is dropped silently."""
    await deps.store.delete_category(category_id, move_to=move_to)
    return {"ok": True}


class IgnoresBody(Body):
    trackers: list[str] = Field(default_factory=list)


@write.put("/library/categories/{category_id}/ignores")
async def set_ignores(category_id: int, body: IgnoresBody, deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.set_category_ignores(category_id, body.trackers)).model_dump()


# ── qBittorrent mapping ──────────────────────────────────────────────────


class QbitBody(Body):
    primary: str = ""
    aliases: list[str] = Field(default_factory=list)


@write.put("/library/categories/{category_id}/qbit")
async def set_qbit(category_id: int, body: QbitBody, deps: DepsDep) -> dict[str, Any]:
    """Replace a subcategory's qBittorrent names in one call, so the admin
    form's save is atomic: a name taken elsewhere leaves nothing changed."""
    return (await deps.store.set_category_qbit(category_id, body.primary, body.aliases)).model_dump()


@read.get("/library/qbit-categories")
async def qbit_categories(deps: DepsDep) -> dict[str, Any]:
    """qBittorrent category names in use on the instances, and what each
    maps to — the admin's list of names still to map."""
    return items([q.model_dump() for q in await deps.store.qbit_categories_in_use()])
