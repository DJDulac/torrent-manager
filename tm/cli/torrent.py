"""``tm torrent``: listing, inspecting and acting on torrents."""

from __future__ import annotations

from typing import Annotated

import typer

from tm.action import ACTIONS, Dispatcher, Params, Request
from tm.cli import EXIT_CONFIG, EXIT_WARNINGS, app
from tm.cli.common import as_json, confirm, open_store, run, state_of
from tm.cli.output import format_bytes, render, short_hash, truncate
from tm.models import TorrentRef
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Filter

torrent_app = typer.Typer(help="List, inspect and act on torrents.", no_args_is_help=True)
app.add_typer(torrent_app, name="torrent")


def _parse_ref(value: str) -> TorrentRef:
    """Accept ``instance/hash``, which is how every row is printed."""
    instance, _, torrent_hash = value.partition("/")
    if not torrent_hash:
        typer.echo(f"tm: {value!r} is not instance/hash", err=True)
        raise typer.Exit(EXIT_CONFIG)
    try:
        return TorrentRef(instance=int(instance), hash=torrent_hash)
    except ValueError as err:
        typer.echo(f"tm: {instance!r} is not an instance id", err=True)
        raise typer.Exit(EXIT_CONFIG) from err


@torrent_app.command("list")
def list_torrents(
    ctx: typer.Context,
    query: Annotated[str, typer.Option("--query", "-q")] = "",
    instance: Annotated[list[int] | None, typer.Option("--instance")] = None,
    tracker: Annotated[list[str] | None, typer.Option("--tracker")] = None,
    group: Annotated[list[str] | None, typer.Option("--group", help="state group")] = None,
    category: Annotated[list[str] | None, typer.Option("--category")] = None,
    tag: Annotated[list[str] | None, typer.Option("--tag")] = None,
    risk: Annotated[list[str] | None, typer.Option("--risk")] = None,
    sort: Annotated[str, typer.Option("--sort")] = "-added_on",
    limit: Annotated[int, typer.Option("--limit")] = 50,
) -> None:
    """List torrents across every instance."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            page = await store.query_torrents(
                Filter(
                    query=query,
                    instances=instance or [],
                    trackers=tracker or [],
                    groups=group or [],
                    categories=category or [],
                    tags=tag or [],
                    risks=risk or [],
                    sort=sort,
                    limit=limit,
                )
            )
        rows = [
            [
                f"{t.instance}/{short_hash(t.hash)}",
                truncate(t.name, 48),
                format_bytes(t.size),
                t.state,
                f"{t.ratio:.2f}",
                (t.tracker.slug if t.tracker else "-"),
                t.risk,
            ]
            for t in page.items
        ]
        render(
            state.output,
            ["REF", "NAME", "SIZE", "STATE", "RATIO", "TRACKER", "RISK"],
            rows,
            {"items": [as_json(t) for t in page.items], "total": page.total},
        )
        if state.output == "table" and page.next_cursor:
            typer.echo(f"\n{len(page.items)} of {page.total}; raise --limit for more", err=True)

    run(body)


@torrent_app.command("show")
def show_torrent(
    ctx: typer.Context, ref: Annotated[str, typer.Argument(help="instance/hash")]
) -> None:
    """Show one torrent, with its announce list."""
    state = state_of(ctx)
    target = _parse_ref(ref)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            torrent = await store.get_torrent(target)
            announces = await store.torrent_trackers(target)
        if state.output == "json":
            render(
                state.output,
                [],
                [],
                {"torrent": as_json(torrent), "trackers": [as_json(a) for a in announces]},
            )
            return
        typer.echo(torrent.name)
        typer.echo(f"  ref:       {torrent.instance}/{torrent.hash}")
        typer.echo(f"  instance:  {torrent.instance_name}")
        typer.echo(f"  size:      {format_bytes(torrent.size)}")
        typer.echo(f"  state:     {torrent.state} ({torrent.state_group})")
        typer.echo(f"  ratio:     {torrent.ratio:.2f}")
        typer.echo(f"  uploaded:  {format_bytes(torrent.uploaded)}")
        typer.echo(f"  category:  {torrent.category or '-'}")
        typer.echo(f"  tags:      {', '.join(torrent.tags) or '-'}")
        typer.echo(f"  save path: {torrent.save_path}")
        typer.echo(f"  tracker:   {torrent.tracker.name if torrent.tracker else '-'}")
        typer.echo(f"  risk:      {torrent.risk} {torrent.risk_reason}")
        typer.echo(f"  cross-seed: on {torrent.cross_seed_count} instance(s)")
        if torrent.note:
            typer.echo(f"  note:      {torrent.note}")
        for announce in announces:
            typer.echo(f"  announce:  {announce.host} status={announce.status} {announce.message}")

    run(body)


@torrent_app.command("action")
def do_action(
    ctx: typer.Context,
    action: Annotated[str, typer.Argument(help=f"one of: {', '.join(sorted(ACTIONS))}")],
    refs: Annotated[list[str], typer.Argument(help="instance/hash, repeatable")],
    category: Annotated[str, typer.Option("--category")] = "",
    tag: Annotated[list[str] | None, typer.Option("--tag")] = None,
    path: Annotated[str, typer.Option("--path")] = "",
    enabled: Annotated[bool | None, typer.Option("--enabled/--no-enabled")] = None,
    delete_files: Annotated[bool, typer.Option("--delete-files")] = False,
    to_instance: Annotated[int, typer.Option("--to-instance")] = 0,
) -> None:
    """Run one action over a set of torrents."""
    state = state_of(ctx)
    targets = [_parse_ref(r) for r in refs]

    if action in ("delete", "set_location"):
        what = "delete" if action == "delete" else "move"
        extra = " and erase their data" if (action == "delete" and delete_files) else ""
        confirm(state, f"{what.capitalize()} {len(targets)} torrent(s){extra}?")

    async def body() -> None:
        async with open_store(state.cfg) as store:
            pool = Pool()
            try:
                dispatcher = Dispatcher(store, pool, Hub(), state.cfg.actions, state.cfg.poll)
                result = await dispatcher.do(
                    Request(
                        action=action,
                        targets=targets,
                        params=Params(
                            category=category,
                            tags=tag or [],
                            path=path,
                            enabled=enabled,
                            delete_files=delete_files,
                            to_instance=to_instance,
                            # The CLI's own prompt is the confirmation.
                            confirm=True,
                        ),
                        actor="cli",
                    )
                )
            finally:
                await pool.aclose()

        if state.output == "json":
            render(state.output, [], [], result.as_json())
        else:
            for ok in result.ok:
                typer.echo(f"ok      {ok.name}: {ok.count}")
            for failed in result.failed:
                typer.echo(f"failed  {failed.name}: {failed.error}", err=True)
        if result.partial:
            raise typer.Exit(EXIT_WARNINGS)
        if result.failed:
            raise typer.Exit(1)

    run(body)


@torrent_app.command("preflight")
def preflight(
    ctx: typer.Context, refs: Annotated[list[str], typer.Argument(help="instance/hash")]
) -> None:
    """Show what an action would affect, including open tracker obligations."""
    state = state_of(ctx)
    targets = [_parse_ref(r) for r in refs]

    async def body() -> None:
        async with open_store(state.cfg) as store:
            pool = Pool()
            try:
                dispatcher = Dispatcher(store, pool, Hub(), state.cfg.actions, state.cfg.poll)
                result = await dispatcher.inspect(targets)
            finally:
                await pool.aclose()
        if state.output == "json":
            render(state.output, [], [], result.as_json())
            return
        typer.echo(f"{result.torrents} torrent(s), {format_bytes(result.size_bytes)}")
        for entry in result.instances:
            typer.echo(f"  {entry.name}: {entry.count}")
        if result.unregistered:
            typer.echo(f"  {result.unregistered} already unregistered")
        for obligation in result.obligations:
            typer.echo(
                f"  OBLIGATION {obligation.tracker}: {truncate(obligation.name, 40)} "
                f"— {obligation.detail}"
            )

    run(body)


@torrent_app.command("note")
def set_note(
    ctx: typer.Context,
    ref: Annotated[str, typer.Argument(help="instance/hash")],
    body_text: Annotated[str, typer.Argument(help="empty to clear")] = "",
) -> None:
    """Annotate a torrent. An empty note clears it."""
    state = state_of(ctx)
    target = _parse_ref(ref)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.get_torrent(target)
            await store.set_note(target, body_text)
        typer.echo("note cleared" if not body_text.strip() else "note saved")

    run(body)
