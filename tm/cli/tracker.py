"""``tm tracker`` and ``tm prowlarr``."""

from __future__ import annotations

import sys
from typing import Annotated

import typer

from tm.cli import app
from tm.cli.common import as_json, confirm, open_store, run, state_of
from tm.cli.output import format_ago, format_bytes, render, truncate
from tm.indexer import SearchRequest, Service
from tm.models import TRACKER_STATES, Policy, Tracker
from tm.store import ProwlarrConfig

tracker_app = typer.Typer(help="Trackers, their hosts and their policies.", no_args_is_help=True)
policy_app = typer.Typer(help="Per-tracker obligations.", no_args_is_help=True)
hosts_app = typer.Typer(help="Announce hosts.", no_args_is_help=True)
subcategories_app = typer.Typer(
    help="Which library subcategories a tracker takes: allowed, ignored or unset.",
    no_args_is_help=True,
)
tracker_app.add_typer(policy_app, name="policy")
tracker_app.add_typer(hosts_app, name="hosts")
tracker_app.add_typer(subcategories_app, name="subcategories")
app.add_typer(tracker_app, name="tracker")

prowlarr_app = typer.Typer(help="The Prowlarr server.", no_args_is_help=True)
app.add_typer(prowlarr_app, name="prowlarr")


# ── Trackers ─────────────────────────────────────────────────────────────


@tracker_app.command("list")
def list_trackers(ctx: typer.Context) -> None:
    """List trackers with their aggregates."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            trackers = await store.list_trackers()
        rows = [
            [
                k.slug,
                truncate(k.name, 28),
                str(k.torrents),
                format_bytes(k.size_bytes),
                format_bytes(k.uploaded),
                str(k.at_risk),
                str(k.breached),
                "yes" if k.policy and k.policy.tracked else "no",
            ]
            for k in trackers
        ]
        render(
            state.output,
            ["SLUG", "NAME", "TORRENTS", "SIZE", "UPLOADED", "AT RISK", "BREACHED", "POLICY"],
            rows,
            [as_json(k) for k in trackers],
        )

    run(body)


@tracker_app.command("show")
def show_tracker(ctx: typer.Context, slug: Annotated[str, typer.Argument()]) -> None:
    """Show one tracker in full."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker = await store.get_tracker(slug)
            categories = await store.categories(tracker.id)
        if state.output == "json":
            render(
                state.output,
                [],
                [],
                {**as_json(tracker), "categories": [as_json(c) for c in categories]},
            )
            return
        typer.echo(f"{tracker.name} ({tracker.slug})")
        typer.echo(f"  site:       {tracker.site_url or '-'}")
        typer.echo(f"  hosts:      {', '.join(tracker.hosts) or '-'}")
        typer.echo(f"  torrents:   {tracker.torrents} ({format_bytes(tracker.size_bytes)})")
        typer.echo(f"  uploaded:   {format_bytes(tracker.uploaded)}")
        typer.echo(f"  at risk:    {tracker.at_risk}   breached: {tracker.breached}")
        typer.echo(f"  categories: {len(categories)}")
        typer.echo(
            f"  library:    {tracker.allowed_subcategories} subcategories allowed, "
            f"{tracker.ignored_subcategories} ignored"
        )
        if tracker.policy and tracker.policy.tracked:
            p = tracker.policy
            typer.echo(
                f"  policy:     min_ratio={p.min_ratio} min_seed_time={p.min_seed_time} "
                f"hnr_window={p.hnr_window} require_both={p.require_both}"
            )

    run(body)


@tracker_app.command("add")
def add_tracker(
    ctx: typer.Context,
    slug: Annotated[str, typer.Argument()],
    name: Annotated[str, typer.Option("--name")] = "",
    site_url: Annotated[str, typer.Option("--site-url")] = "",
    host: Annotated[
        list[str] | None, typer.Option("--host", help="announce host; repeatable")
    ] = None,
) -> None:
    """Add a tracker Prowlarr does not index."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker_id = await store.upsert_tracker(
                Tracker(slug=slug, name=name or slug, site_url=site_url)
            )
            for entry in host or []:
                await store.add_tracker_host(tracker_id, entry)
        typer.echo(f"added tracker {slug}")

    run(body)


@tracker_app.command("remove")
def remove_tracker(ctx: typer.Context, slug: Annotated[str, typer.Argument()]) -> None:
    """Remove a tracker. Its torrents keep existing, unattributed."""
    state = state_of(ctx)
    confirm(state, f"Remove tracker {slug}?")

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.delete_tracker(slug)
        typer.echo(f"removed tracker {slug}")

    run(body)


@tracker_app.command("unattributed")
def unattributed(ctx: typer.Context) -> None:
    """Announce hosts with no tracker, and how many torrents wait on them."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            hosts = await store.unattributed_hosts()
        rows = [[h.host, str(h.torrents)] for h in hosts]
        render(
            state.output,
            ["HOST", "TORRENTS"],
            rows,
            [{"host": h.host, "torrents": h.torrents} for h in hosts],
        )

    run(body)


# ── Policy ───────────────────────────────────────────────────────────────


@policy_app.command("set")
def set_policy(
    ctx: typer.Context,
    slug: Annotated[str, typer.Argument()],
    min_ratio: Annotated[float | None, typer.Option("--min-ratio")] = None,
    min_seed_time: Annotated[int | None, typer.Option("--min-seed-time", help="seconds")] = None,
    hnr_window: Annotated[int | None, typer.Option("--hnr-window", help="seconds")] = None,
    target_ratio: Annotated[float | None, typer.Option("--target-ratio")] = None,
    max_active: Annotated[int | None, typer.Option("--max-active")] = None,
    require_both: Annotated[
        bool, typer.Option("--require-both", help="ratio AND seed time, not either")
    ] = False,
    notes: Annotated[str, typer.Option("--notes")] = "",
) -> None:
    """Set a tracker's obligations. Most trackers mean "ratio OR seed time"."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker = await store.get_tracker(slug)
            await store.set_policy(
                tracker.id,
                Policy(
                    min_ratio=min_ratio,
                    min_seed_time=min_seed_time,
                    hnr_window=hnr_window,
                    target_ratio=target_ratio,
                    max_active=max_active,
                    require_both=require_both,
                    notes=notes,
                ),
            )
        typer.echo(f"policy set for {slug}")

    run(body)


# ── Hosts ────────────────────────────────────────────────────────────────


@hosts_app.command("add")
def add_host(
    ctx: typer.Context,
    slug: Annotated[str, typer.Argument()],
    host: Annotated[str, typer.Argument()],
) -> None:
    """Bind an announce host to a tracker, re-attributing its torrents."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker = await store.get_tracker(slug)
            await store.add_tracker_host(tracker.id, host)
        typer.echo(f"{host} -> {slug}")

    run(body)


@hosts_app.command("remove")
def remove_host(ctx: typer.Context, host: Annotated[str, typer.Argument()]) -> None:
    """Unbind an announce host."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.remove_tracker_host(host)
        typer.echo(f"removed host {host}")

    run(body)


# ── Library subcategories ────────────────────────────────────────────────


@subcategories_app.command("list")
def list_subcategories(ctx: typer.Context, slug: Annotated[str, typer.Argument()]) -> None:
    """Every library subcategory with this tracker's answer for it. Unset
    ones are not counted in the library's WITH / IGNORED / WITHOUT, unless
    the content is already on the tracker."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker = await store.get_tracker(slug)
            subs = await store.tracker_subcategories(tracker.id)
        render(
            state.output,
            ["PATH", "NAME", "KIND", "STATE"],
            [[s.path, f"{s.category} / {s.name}", s.kind, s.state] for s in subs],
            [as_json(s) for s in subs],
        )

    run(body)


@subcategories_app.command("set")
def set_subcategories(
    ctx: typer.Context,
    slug: Annotated[str, typer.Argument()],
    to: Annotated[str, typer.Argument(metavar="STATE", help=" | ".join(TRACKER_STATES))],
    refs: Annotated[
        list[str],
        typer.Argument(
            metavar="CATEGORY...",
            help="subcategory paths or ids; a top-level category stands for all of its subcategories",
        ),
    ],
) -> None:
    """Set this tracker's answer for some subcategories; the rest keep theirs."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            tracker = await store.get_tracker(slug)
            ids: list[int] = []
            for ref in refs:
                category = await store.resolve_category(ref)
                ids += [c.id for c in category.children] if category.parent == 0 else [category.id]
            subs = await store.set_tracker_subcategories(tracker.id, dict.fromkeys(ids, to))
        changed = [s.path for s in subs if s.id in ids]
        typer.echo(f"{slug}: {to} for {', '.join(changed) or 'nothing'}")

    run(body)


# ── Prowlarr ─────────────────────────────────────────────────────────────


@prowlarr_app.command("set")
def set_prowlarr(
    ctx: typer.Context,
    url: Annotated[str, typer.Option("--url", help="base URL of the Prowlarr server")],
    api_key: Annotated[str, typer.Option("--api-key", help="read from stdin if '-'")] = "",
) -> None:
    """Configure Prowlarr. The key is verified before it is saved."""
    state = state_of(ctx)
    key = sys.stdin.readline().rstrip("\n") if api_key == "-" else api_key

    async def body() -> None:
        async with open_store(state.cfg) as store:
            if key:
                found = await Service(store).test(url, key)
                typer.echo(f"verified: {found} torrent indexer(s)")
            await store.set_prowlarr(ProwlarrConfig(base_url=url, api_key=key))
        typer.echo("prowlarr configured")

    run(body)


@prowlarr_app.command("status")
def prowlarr_status(ctx: typer.Context) -> None:
    """Show the stored configuration and the last sync result."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            cfg = await store.get_prowlarr()
        if state.output == "json":
            render(state.output, [], [], cfg.as_json())
            return
        typer.echo(f"url:        {cfg.base_url}")
        typer.echo(f"enabled:    {'yes' if cfg.enabled else 'no'}")
        typer.echo(
            f"api key:    {'set' if cfg.api_key else 'unreadable' if cfg.undecryptable else 'not set'}"
        )
        typer.echo(f"last sync:  {format_ago(cfg.last_sync_at)}")
        if cfg.last_error:
            typer.echo(f"last error: {cfg.last_error}")

    run(body)


@prowlarr_app.command("sync")
def sync_prowlarr(ctx: typer.Context) -> None:
    """Pull indexers, their announce hosts and their taxonomy."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            result = await Service(store).sync()
        if state.output == "json":
            render(state.output, [], [], result.as_json())
            return
        typer.echo(
            f"indexers={result.indexers} trackers={result.trackers} hosts={result.hosts} "
            f"categories={result.categories} skipped={result.skipped}"
        )
        for warning in result.warnings:
            typer.echo(f"  warning: {warning}", err=True)
        for failure in result.failed:
            typer.echo(f"  failed:  {failure.tracker}: {failure.error}", err=True)

    run(body)


@prowlarr_app.command("remove")
def remove_prowlarr(ctx: typer.Context) -> None:
    """Forget the Prowlarr configuration. Trackers keep their policies."""
    state = state_of(ctx)
    confirm(state, "Remove the Prowlarr configuration?")

    async def body() -> None:
        async with open_store(state.cfg) as store:
            await store.delete_prowlarr()
        typer.echo("prowlarr configuration removed")

    run(body)


@prowlarr_app.command("search")
def search(
    ctx: typer.Context,
    query: Annotated[str, typer.Argument(help="what to search for")] = "",
    tracker: Annotated[list[str] | None, typer.Option("--tracker", help="slug; repeatable")] = None,
    category: Annotated[list[int] | None, typer.Option("--cat", help="repeatable")] = None,
    limit: Annotated[int, typer.Option("--limit")] = 25,
) -> None:
    """Search across indexers, annotated with what you already hold."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            result = await Service(store).search(
                SearchRequest(
                    query=query,
                    trackers=tracker or [],
                    categories=category or [],
                    limit=limit,
                )
            )
        rows = [
            [
                truncate(item.title, 56),
                item.tracker.name or item.tracker.slug,
                format_bytes(item.size),
                str(item.seeders),
                "held"
                if item.local.present_on
                else ("candidate" if item.local.cross_seed_candidate else ""),
            ]
            for item in result.items
        ]
        render(
            state.output,
            ["TITLE", "TRACKER", "SIZE", "SEEDERS", "LOCAL"],
            rows,
            result.as_json(),
        )

    run(body)
