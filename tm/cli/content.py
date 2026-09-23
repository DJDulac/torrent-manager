"""``tm content`` and ``tm upload``: content identity and prepared uploads."""

from __future__ import annotations

from pathlib import Path
from typing import Annotated

import typer

from tm.cli import EXIT_CONFIG, EXIT_WARNINGS, app
from tm.cli.common import as_json, open_store, run, state_of
from tm.cli.output import format_bytes, render, short_hash, truncate
from tm.content import Scanner
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import GroupFilter
from tm.upload import PrepareRequest, Service

content_app = typer.Typer(help="Content identity and the scan.", no_args_is_help=True)
app.add_typer(content_app, name="content")

upload_app = typer.Typer(help="Prepare an upload. It never submits.", no_args_is_help=True)
app.add_typer(upload_app, name="upload")


# ── The scan ─────────────────────────────────────────────────────────────


@content_app.command("status")
def status(ctx: typer.Context) -> None:
    """How much of the pool has been identified."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            progress = await store.scan_progress()
        if state.output == "json":
            render(state.output, [], [], progress.as_json())
            return
        typer.echo(f"paused:      {'yes' if progress.state.paused else 'no'}")
        typer.echo(f"torrents:    {progress.torrents} ({progress.hashes} distinct)")
        typer.echo(f"scanned:     {progress.scanned}")
        typer.echo(f"pending:     {progress.pending}")
        typer.echo(f"retry:       {progress.retry}")
        typer.echo(f"unsupported: {progress.unsupported}")
        typer.echo(f"groups:      {progress.groups}")
        typer.echo(f"sweeps:      {progress.state.sweep}")

    run(body)


@content_app.command("scan")
def scan(
    ctx: typer.Context,
    once: Annotated[bool, typer.Option("--once", help="one batch, then stop")] = False,
) -> None:
    """Run the identity scan in the foreground.

    Normally `tm serve` does this; running it here is for catching up a
    large pool without leaving the server going.
    """
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            pool = Pool()
            try:
                scanner = Scanner(
                    store, Hub(), pool, state.cfg.content, state.cfg.poll.timeout.total_seconds()
                )
                total = 0
                while True:
                    done = await scanner.batch()
                    total += done
                    typer.echo(f"scanned {done} (total {total})", err=True)
                    if once or done == 0:
                        break
            finally:
                await pool.aclose()
        typer.echo(f"done: {total} torrent(s) looked at")

    run(body)


@content_app.command("pause")
def pause(ctx: typer.Context) -> None:
    """Pause the scan, including one running inside `tm serve`."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.set_scan_paused(True)
        typer.echo("scan paused")

    run(body)


@content_app.command("resume")
def resume(ctx: typer.Context) -> None:
    """Resume the scan."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.set_scan_paused(False)
        typer.echo("scan resumed")

    run(body)


@content_app.command("rescan")
def rescan(ctx: typer.Context) -> None:
    """Re-arm every identity, so the next sweep recomputes it."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            count = await store.rearm_content()
        typer.echo(f"re-armed {count} identity/identities")

    run(body)


# ── Groups ───────────────────────────────────────────────────────────────


@content_app.command("groups")
def groups(
    ctx: typer.Context,
    missing: Annotated[
        bool, typer.Option("--missing", help="only groups absent from a tracker you use")
    ] = False,
    query: Annotated[str, typer.Option("--query", "-q")] = "",
    limit: Annotated[int, typer.Option("--limit")] = 50,
) -> None:
    """List content groups."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            page = await store.content_groups(
                GroupFilter(missing_only=missing, query=query, limit=limit)
            )
        rows = [
            [
                short_hash(g.key),
                truncate(g.sample_name, 44),
                format_bytes(g.content_size),
                str(g.hashes),
                "yes" if g.verified else "no",
                ",".join(t.slug for t in g.on) or "-",
                ",".join(t.slug for t in g.missing_from) or "-",
            ]
            for g in page.items
        ]
        render(
            state.output,
            ["KEY", "NAME", "SIZE", "COPIES", "VERIFIED", "ON", "MISSING FROM"],
            rows,
            page.as_json(),
        )

    run(body)


@content_app.command("show")
def show_group(ctx: typer.Context, key: Annotated[str, typer.Argument()]) -> None:
    """Show one group: its members, near misses and missing trackers."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            detail = await store.content_group(key)
        if state.output == "json":
            render(state.output, [], [], detail.as_json())
            return
        group = detail.group
        typer.echo(
            f"{group.sample_name}  ({format_bytes(group.content_size)}, {group.file_count} files)"
        )
        typer.echo(f"  key:      {group.key}")
        typer.echo(f"  copies:   {group.hashes} hash(es), {group.members} member(s)")
        typer.echo(
            f"  verified: {'yes — byte-identical' if group.verified else 'no — layout matches, not proven'}"
        )
        if group.attribution_pending:
            typer.echo(f"  note:     {group.unattributed} member(s) not yet attributed")
        typer.echo(f"  on:       {', '.join(t.name for t in group.on) or '-'}")
        typer.echo(f"  missing:  {', '.join(t.name for t in group.missing_from) or '-'}")
        for member in detail.torrents:
            mark = "verified" if member.verified else "unverified"
            typer.echo(
                f"  member    {member.instance}/{short_hash(member.hash)} {member.instance_name} [{mark}]"
            )
        for related in detail.related:
            typer.echo(
                f"  related   {related.instance}/{short_hash(related.hash)} {truncate(related.name, 40)}"
            )

    run(body)


# ── Prepared uploads ─────────────────────────────────────────────────────


@upload_app.command("prepare")
def prepare(
    ctx: typer.Context,
    key: Annotated[str, typer.Argument(help="content group key")],
    tracker: Annotated[str, typer.Option("--tracker", help="target tracker slug")],
    category: Annotated[str, typer.Option("--category")] = "",
) -> None:
    """Build the title, description and warnings for an upload."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            pool = Pool()
            try:
                service = Service(store, pool, state.cfg.poll.timeout.total_seconds(), "cli")
                draft = await store.content_draft(key)
                result = await service.prepare(
                    PrepareRequest(
                        layout_key=key,
                        tracker=tracker,
                        category=category,
                        draft=draft,
                        save_draft=False,
                    )
                )
            finally:
                await pool.aclose()
        if state.output == "json":
            render(state.output, [], [], result.as_json())
            return
        typer.echo(f"tracker:  {result.tracker.name}")
        typer.echo(f"title:    {result.title}")
        if result.upload_url:
            typer.echo(f"form:     {result.upload_url}")
        typer.echo(f"torrent:  {result.torrent.filename} ({result.torrent.size_bytes} bytes)")
        typer.echo(
            f"infohash: {result.torrent.infohash}"
            + ("  (changed)" if result.torrent.infohash_changed else "  (unchanged)")
        )
        typer.echo("\n--- description ---")
        typer.echo(result.description)
        if result.warnings:
            typer.echo("\n--- warnings ---", err=True)
            for warning in result.warnings:
                typer.echo(f"  - {warning}", err=True)
            # Exit 2, so a scripted preparation notices. They never block:
            # the operator knows their tracker better than this does.
            raise typer.Exit(EXIT_WARNINGS)

    run(body)


@upload_app.command("torrent")
def write_torrent(
    ctx: typer.Context,
    key: Annotated[str, typer.Argument(help="content group key")],
    tracker: Annotated[str, typer.Option("--tracker")],
    out: Annotated[str, typer.Option("--out", help="directory to write into")] = ".",
) -> None:
    """Write the rewritten .torrent to a file."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            pool = Pool()
            try:
                service = Service(store, pool, state.cfg.poll.timeout.total_seconds(), "cli")
                data, filename = await service.torrent(
                    PrepareRequest(layout_key=key, tracker=tracker)
                )
            finally:
                await pool.aclose()
        directory = Path(out)
        if not directory.is_dir():
            typer.echo(f"tm: {out} is not a directory", err=True)
            raise typer.Exit(EXIT_CONFIG)
        path = directory / filename
        path.write_bytes(data)
        typer.echo(f"wrote {path} ({len(data)} bytes)")

    run(body)


@upload_app.command("template")
def show_template(
    ctx: typer.Context, tracker: Annotated[str, typer.Argument(help="tracker slug")]
) -> None:
    """Show a tracker's upload rules."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.get_tracker(tracker)
            template = await store.upload_template(tracker)
        render(state.output, [], [], as_json(template))
        if state.output == "table":
            typer.echo(f"enabled:      {'yes' if template.enabled else 'no'}")
            typer.echo(f"source flag:  {template.source_flag or '-'}")
            typer.echo(f"announce:     {'stored' if template.announce_set else 'not set'}")
            typer.echo(f"min length:   {template.min_description}")
            typer.echo(f"upload form:  {template.upload_url or '-'}")

    run(body)
