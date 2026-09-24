"""``tm library``: categories, the qBittorrent mapping, and the catalogue.

A category is named by its path — ``video`` or ``video/movies`` — or by id.
"""

from __future__ import annotations

from typing import Annotated

import typer

from tm.cli import app
from tm.cli.common import confirm, open_store, run, state_of
from tm.cli.output import render
from tm.models import KINDS
from tm.store import UNSORTED

library_app = typer.Typer(
    help="The library: categories and the content filed in them.", no_args_is_help=True
)
category_app = typer.Typer(help="Categories and subcategories.", no_args_is_help=True)
library_app.add_typer(category_app, name="category")
app.add_typer(library_app, name="library")

KIND_HELP = f"how titles are recognised: {', '.join(KINDS)}"


# ── Categories ───────────────────────────────────────────────────────────


@category_app.command("list")
def list_categories(ctx: typer.Context) -> None:
    """The category tree, with what each holds and how it maps to qBittorrent."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tree = await store.category_tree()
        rows: list[list[str]] = []
        for top in tree:
            rows.append(
                [
                    top.path,
                    top.name,
                    "",
                    str(top.works),
                    str(top.releases),
                    "",
                    ", ".join(top.ignores),
                ]
            )
            for child in top.children:
                qbit = ", ".join(f"{q.name}{'*' if q.primary else ''}" for q in child.qbit)
                rows.append(
                    [
                        child.path,
                        f"  {child.name}",
                        child.kind,
                        str(child.works),
                        str(child.releases),
                        qbit,
                        ", ".join(child.ignores),
                    ]
                )
        render(
            state.output,
            ["PATH", "NAME", "KIND", "WORKS", "RELEASES", "QBITTORRENT (*=primary)", "IGNORES"],
            rows,
            [c.model_dump() for c in tree],
        )

    run(body)


@category_app.command("add")
def add_category(
    ctx: typer.Context,
    name: Annotated[str, typer.Argument(help="display name")],
    parent: Annotated[
        str, typer.Option("--parent", help="the top-level category, for a subcategory")
    ] = "",
    kind: Annotated[str, typer.Option("--kind", help=KIND_HELP)] = "",
    slug: Annotated[
        str, typer.Option("--slug", help="URL segment; derived from the name if omitted")
    ] = "",
) -> None:
    """Add a top-level category, or a subcategory with --parent."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            parent_id = (await store.resolve_category(parent)).id if parent else 0
            created = await store.create_category(name, parent=parent_id, kind=kind, slug=slug)
        typer.echo(f"added {created.path} ({created.id})")

    run(body)


@category_app.command("edit")
def edit_category(
    ctx: typer.Context,
    ref: Annotated[str, typer.Argument(help="path or id")],
    name: Annotated[str | None, typer.Option("--name")] = None,
    slug: Annotated[str | None, typer.Option("--slug")] = None,
    position: Annotated[int | None, typer.Option("--position")] = None,
    kind: Annotated[str | None, typer.Option("--kind", help=KIND_HELP)] = None,
    parent: Annotated[
        str | None, typer.Option("--parent", help="move under this category; '' for top level")
    ] = None,
) -> None:
    """Change a category. Omitted options are left alone."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            target = await store.resolve_category(ref)
            parent_id: int | None = None
            if parent is not None:
                parent_id = (await store.resolve_category(parent)).id if parent else 0
            updated = await store.update_category(
                target.id, name=name, slug=slug, position=position, kind=kind, parent=parent_id
            )
        typer.echo(f"updated {updated.path}")

    run(body)


@category_app.command("remove")
def remove_category(
    ctx: typer.Context,
    ref: Annotated[str, typer.Argument(help="path or id")],
    move_to: Annotated[
        str,
        typer.Option("--move-to", help=f"where its works go: a subcategory, or {UNSORTED!r}"),
    ] = "",
) -> None:
    """Remove a category. A subcategory holding works needs --move-to."""
    state = state_of(ctx)
    confirm(state, f"Remove category {ref}?")

    async def body() -> None:
        async with open_store(state.cfg) as store:
            target = await store.resolve_category(ref)
            destination = move_to
            if move_to and move_to != UNSORTED:
                destination = str((await store.resolve_category(move_to)).id)
            await store.delete_category(target.id, move_to=destination)
        typer.echo(f"removed {target.path}")

    run(body)


@category_app.command("ignore")
def set_ignores(
    ctx: typer.Context,
    ref: Annotated[str, typer.Argument(help="path or id")],
    trackers: Annotated[
        list[str] | None, typer.Argument(help="tracker slugs; none clears the list")
    ] = None,
) -> None:
    """Set the trackers a category ignores. On a top-level category the list
    applies to every subcategory beneath it."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            target = await store.resolve_category(ref)
            updated = await store.set_category_ignores(target.id, trackers or [])
        typer.echo(f"{updated.path} ignores: {', '.join(updated.ignores) or 'nothing'}")

    run(body)


# ── qBittorrent mapping ──────────────────────────────────────────────────


@category_app.command("map")
def map_qbit(
    ctx: typer.Context,
    ref: Annotated[str, typer.Argument(help="subcategory path or id")],
    qbit_category: Annotated[str, typer.Argument(help="the qBittorrent category name")],
    alias: Annotated[
        bool, typer.Option("--alias", help="recognise it when reading, but write the primary")
    ] = False,
) -> None:
    """Map a qBittorrent category onto a subcategory. Without --alias it
    becomes the primary name, which tm writes when it sets a category."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            target = await store.resolve_category(ref)
            await store.map_qbit(target.id, qbit_category, primary=not alias)
        role = "alias" if alias else "primary"
        typer.echo(f"{qbit_category} → {target.path} ({role})")

    run(body)


@category_app.command("unmap")
def unmap_qbit(
    ctx: typer.Context,
    qbit_category: Annotated[str, typer.Argument(help="the qBittorrent category name")],
) -> None:
    """Remove a qBittorrent category from whichever subcategory has it."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.unmap_qbit(qbit_category)
        typer.echo(f"unmapped {qbit_category}")

    run(body)


@library_app.command("qbit")
def qbit_in_use(ctx: typer.Context) -> None:
    """qBittorrent categories in use on the instances, and what each maps to."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            in_use = await store.qbit_categories_in_use()
        render(
            state.output,
            ["QBITTORRENT", "TORRENTS", "MAPS TO"],
            [[q.name, str(q.torrents), q.path or "-"] for q in in_use],
            [q.model_dump() for q in in_use],
        )

    run(body)
