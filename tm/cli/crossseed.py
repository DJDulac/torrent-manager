"""``tm cross-seed``: find content already held on other trackers, and add
their torrents pointed at the data that is there. See docs/cross-seed.md."""

from __future__ import annotations

import asyncio
from typing import Annotated

import typer

from tm.cli import EXIT_FAILURE, app
from tm.cli.common import open_store, run, state_of
from tm.cli.instance import instance_app
from tm.cli.output import format_bytes, render, truncate
from tm.crossseed import ssh as tm_ssh
from tm.crossseed.worker import CrossSeed, plan_sources
from tm.indexer import Service as IndexerService
from tm.models import (
    LABELS,
    MATCH_APPROVED,
    MATCH_FAILED,
    MATCH_PENDING,
    MATCH_REJECTED,
    RUN_CANCELLED,
    RUN_PAUSED,
    RUN_RUNNING,
    CrossSeedFilters,
    CrossSeedRun,
    InstanceSSH,
)
from tm.qbit import Pool
from tm.store import Store

cross_app = typer.Typer(
    help="Find held content on other trackers, and seed it there too.", no_args_is_help=True
)
app.add_typer(cross_app, name="cross-seed")


def _describe(run: CrossSeedRun) -> str:
    return (
        f"run {run.id}: {run.state}, {run.position}/{run.total} looked at — "
        f"{run.searched} searched, {run.skipped} skipped, {run.found} found"
        + (f" ({run.error})" if run.error else "")
    )


@cross_app.command("run")
def start(
    ctx: typer.Context,
    tracker: Annotated[
        list[str], typer.Option("--tracker", "-t", help="a tracker to search; repeatable")
    ],
    instance: Annotated[
        list[str] | None, typer.Option("--instance", "-i", help="only this instance's torrents")
    ] = None,
    category: Annotated[
        list[str] | None, typer.Option("--category", "-c", help="only this category")
    ] = None,
    torrents: Annotated[
        bool, typer.Option("--torrents/--no-torrents", help="look at the instances' torrents")
    ] = True,
    data: Annotated[
        bool, typer.Option("--data", help="look at the data folders of instances with SSH")
    ] = False,
    again: Annotated[
        bool, typer.Option("--again", help="search again what was searched lately")
    ] = False,
    foreground: Annotated[
        bool,
        typer.Option("--foreground", help="work through it here, rather than in `tm serve`"),
    ] = False,
) -> None:
    """Start a run over the chosen trackers. `tm serve` works through it;
    --foreground does it here and waits."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            by_slug = {k.slug: k for k in await store.list_trackers()}
            unknown = [s for s in tracker if s not in by_slug or not by_slug[s].prowlarr_id]
            if unknown:
                raise typer.BadParameter(
                    f"not a tracker Prowlarr can search: {', '.join(unknown)}",
                    param_hint="--tracker",
                )
            ids = [(await store.resolve_instance(i)).id for i in instance or []]
            settings = await store.cross_seed_settings()
            filters = CrossSeedFilters(
                instances=ids, categories=category or [], torrents=torrents, data=data
            )
            sources = await plan_sources(store, filters, settings.min_size_bytes)
            made = await store.create_cross_seed_run(
                [by_slug[s].id for s in dict.fromkeys(tracker)], filters, again, sources
            )
            typer.echo(f"run {made.id}: {made.total} content(s) to look at")
            if foreground:
                await _work(store, state.cfg.poll.timeout.total_seconds(), made.id)
            else:
                typer.echo("`tm serve` works through it: `tm cross-seed status` to follow")

    run(body)


async def _work(store: Store, qbit_timeout: float, run_id: int) -> None:
    pool = Pool()
    try:
        worker = CrossSeed(store, None, pool, IndexerService(store), qbit_timeout)
        while True:
            wait = await worker.tick()
            current = await store.cross_seed_run(run_id)
            typer.echo(_describe(current), err=True)
            if current.state not in (RUN_RUNNING,):
                break
            await asyncio.sleep(wait)
        # What was approved on its own is added; rechecks finish in `tm serve`.
        await worker.inject_approved()
    finally:
        await pool.aclose()


@cross_app.command("status")
def status(ctx: typer.Context) -> None:
    """The run going (or the last one), and the matches by state."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            active = await store.active_cross_seed_run()
            runs = await store.cross_seed_runs(limit=1)
            counts = await store.cross_seed_counts()
        shown = active or (runs[0] if runs else None)
        if state.output == "json":
            render(
                state.output,
                [],
                [],
                {"run": shown.model_dump() if shown else None, "counts": counts},
            )
            return
        typer.echo(_describe(shown) if shown else "no run yet")
        for key, count in sorted(counts.items()):
            typer.echo(f"  {key}: {count}")

    run(body)


def _move(name: str, allowed: tuple[str, ...], to: str) -> None:
    @cross_app.command(name)
    def command(ctx: typer.Context) -> None:
        state = state_of(ctx)

        async def body() -> None:
            async with open_store(state.cfg) as store:
                active = await store.active_cross_seed_run()
                if active is None or active.state not in allowed:
                    typer.echo(f"no run to {name}", err=True)
                    raise typer.Exit(EXIT_FAILURE)
                await store.set_cross_seed_run_state(active.id, to)
            typer.echo(f"run {active.id}: {to}")

        run(body)

    command.__doc__ = f"{name.capitalize()} the run going, including one inside `tm serve`."


_move("pause", (RUN_RUNNING,), RUN_PAUSED)
_move("resume", (RUN_PAUSED,), RUN_RUNNING)
_move("cancel", (RUN_RUNNING, RUN_PAUSED), RUN_CANCELLED)


@cross_app.command("matches")
def matches(
    ctx: typer.Context,
    state_filter: Annotated[
        list[str] | None, typer.Option("--state", "-s", help="e.g. pending; repeatable")
    ] = None,
    limit: Annotated[int, typer.Option("--limit")] = 50,
) -> None:
    """What runs found: kind, state, tracker, and the release."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            found = await store.cross_seed_matches(states=state_filter or None, limit=limit)
        rows = [
            [
                str(m.id),
                m.kind + (" renamed" if m.renamed else ""),
                m.state,
                m.tracker.slug if m.tracker else "-",
                truncate(m.title, 60),
                format_bytes(m.size),
                truncate(m.error or m.evidence.get("reason", ""), 50),
            ]
            for m in found
        ]
        render(
            state.output,
            ["ID", "KIND", "STATE", "TRACKER", "RELEASE", "SIZE", "NOTE"],
            rows,
            [m.model_dump() for m in found],
        )

    run(body)


def _decide(name: str, to: str, sources: tuple[str, ...], doc: str) -> None:
    @cross_app.command(name)
    def command(
        ctx: typer.Context, ids: Annotated[list[int], typer.Argument(help="match ids")]
    ) -> None:
        state = state_of(ctx)

        async def body() -> None:
            async with open_store(state.cfg) as store:
                changed = [
                    i for i in ids if await store.set_cross_seed_match(i, to, only_from=sources)
                ]
            typer.echo(f"{to}: {', '.join(map(str, changed)) or 'none'}")
            if len(changed) < len(ids):
                left = [i for i in ids if i not in changed]
                typer.echo(
                    f"not {to} (not in a state to be): {', '.join(map(str, left))}", err=True
                )

        run(body)

    command.__doc__ = doc


_decide(
    "approve",
    MATCH_APPROVED,
    (MATCH_PENDING, MATCH_FAILED, MATCH_REJECTED),
    "Add these matches; `tm serve` adds and rechecks them.",
)
_decide("reject", MATCH_REJECTED, (MATCH_PENDING, MATCH_FAILED), "Leave these matches out.")


@cross_app.command("settings")
def settings(
    ctx: typer.Context,
    auto_proven: Annotated[
        bool | None,
        typer.Option("--auto-proven/--no-auto-proven", help="add proven matches unasked"),
    ] = None,
    label: Annotated[str | None, typer.Option("--label", help=" | ".join(LABELS))] = None,
    tag: Annotated[str | None, typer.Option("--tag")] = None,
    category: Annotated[str | None, typer.Option("--category")] = None,
    delay: Annotated[int | None, typer.Option("--delay", help="seconds between searches")] = None,
    research_days: Annotated[
        int | None, typer.Option("--research-days", help="search a content again after")
    ] = None,
    min_size_mib: Annotated[int | None, typer.Option("--min-size-mib")] = None,
) -> None:
    """Show the settings; with options, change those."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            current = await store.cross_seed_settings()
            changes = {
                k: v
                for k, v in {
                    "auto_proven": auto_proven,
                    "label": label,
                    "tag": tag,
                    "category": category,
                    "delay_s": delay,
                    "research_days": research_days,
                    "min_size_bytes": min_size_mib * 1024 * 1024
                    if min_size_mib is not None
                    else None,
                }.items()
                if v is not None
            }
            if changes:
                current = await store.set_cross_seed_settings(current.model_copy(update=changes))
        render(
            state.output,
            ["SETTING", "VALUE"],
            [[k, str(v)] for k, v in current.model_dump().items()],
            current.model_dump(),
        )

    run(body)


# ── tm instance ssh ──────────────────────────────────────────────────────

ssh_app = typer.Typer(
    help="Reach an instance's storage over SSH (SFTP), for cross-seed.", no_args_is_help=True
)
instance_app.add_typer(ssh_app, name="ssh")


@ssh_app.command("key")
def ssh_key(ctx: typer.Context) -> None:
    """tm's public key: add it to each host's authorized_keys."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            typer.echo(await tm_ssh.public_key(store))

    run(body)


@ssh_app.command("show")
def ssh_show(ctx: typer.Context, instance: Annotated[str, typer.Argument()]) -> None:
    """How tm reaches the instance's storage."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            found = await store.resolve_instance(instance)
            ssh = await store.instance_ssh(found.id)
        if state.output == "json":
            render(state.output, [], [], ssh.model_dump())
            return
        if not ssh.configured:
            typer.echo("not set")
            return
        typer.echo(f"host:       {ssh.user}@{ssh.host}:{ssh.port}")
        typer.echo(f"host key:   {ssh.host_key or '(not recorded: run test)'}")
        typer.echo(f"link folder: {ssh.link_dir or '-'}")
        for line in ssh.mappings.splitlines():
            typer.echo(f"mapping:    {line}")
        for line in ssh.data_roots.splitlines():
            typer.echo(f"data root:  {line}")

    run(body)


@ssh_app.command("set")
def ssh_set(
    ctx: typer.Context,
    instance: Annotated[str, typer.Argument()],
    host: Annotated[str, typer.Option("--host", help="empty forgets it")] = "",
    port: Annotated[int, typer.Option("--port")] = 22,
    user: Annotated[str, typer.Option("--user")] = "",
    mapping: Annotated[
        list[str] | None,
        typer.Option("--map", help="'qBittorrent path => host path'; repeatable"),
    ] = None,
    data_root: Annotated[
        list[str] | None, typer.Option("--data-root", help="a folder to look at; repeatable")
    ] = None,
    link_dir: Annotated[
        str, typer.Option("--link-dir", help="where hardlinks go, on the data's disk")
    ] = "",
) -> None:
    """Set how tm reaches the instance's storage — all of it. Paths are as
    qBittorrent sees them. Run `test` next: it records the host's key."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            found = await store.resolve_instance(instance)
            saved = await store.set_instance_ssh(
                found.id,
                InstanceSSH(
                    host=host,
                    port=port,
                    user=user,
                    mappings="\n".join(mapping or []),
                    data_roots="\n".join(data_root or []),
                    link_dir=link_dir,
                ),
            )
        typer.echo(
            f"{found.name}: {saved.user}@{saved.host}:{saved.port}"
            if saved.configured
            else f"{found.name}: SSH forgotten"
        )

    run(body)


@ssh_app.command("test")
def ssh_test(ctx: typer.Context, instance: Annotated[str, typer.Argument()]) -> None:
    """Connect — recording the host's key the first time — and check each
    data root, and that the link folder takes hardlinks."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            found = await store.resolve_instance(instance)
            report = await tm_ssh.check(store, found.id)
        if state.output == "json":
            render(state.output, [], [], report)
        else:
            for c in report["checks"]:
                typer.echo(f"{'ok ' if c['ok'] else 'NO '} {c['name']}: {c['detail']}")
        if not report["ok"]:
            raise typer.Exit(EXIT_FAILURE)

    run(body)
