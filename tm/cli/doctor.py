"""``tm doctor``, ``tm config`` and ``tm secret``."""

from __future__ import annotations

import shutil
import sys
from collections.abc import Callable
from pathlib import Path

import typer
import yaml

from tm import __version__, secret
from tm.cli import EXIT_FAILURE, EXIT_WARNINGS, app
from tm.cli.common import confirm, open_store, run, state_of
from tm.cli.output import format_ago, format_bytes
from tm.config import Config, locate
from tm.duration import format_duration
from tm.store import NotFoundError, Store, load_migrations

config_app = typer.Typer(help="Inspect the bootstrap configuration.", no_args_is_help=True)
app.add_typer(config_app, name="config")

secret_app = typer.Typer(help="The credential encryption key.", no_args_is_help=True)
app.add_typer(secret_app, name="secret")


# ── config ───────────────────────────────────────────────────────────────


def _to_yaml(cfg: Config) -> str:
    """Render the resolved config, with durations in the Go spelling an
    operator's existing file already uses."""

    def convert(value: object) -> object:
        if hasattr(value, "total_seconds"):
            return format_duration(value)  # type: ignore[arg-type]
        if isinstance(value, dict):
            return {k: convert(v) for k, v in value.items()}
        if isinstance(value, list):
            return [convert(v) for v in value]
        return value

    return yaml.safe_dump(convert(cfg.model_dump()), sort_keys=False, default_flow_style=False)


@config_app.command("show")
def show_config(ctx: typer.Context) -> None:
    """Print the resolved configuration, after file and environment."""
    state = state_of(ctx)
    typer.echo(_to_yaml(state.cfg))


@config_app.command("path")
def config_path(ctx: typer.Context) -> None:
    """Print where the configuration was loaded from."""
    state = state_of(ctx)
    typer.echo(state.cfg.path or "(defaults; no file found)")


@config_app.command("init")
def init_config() -> None:
    """Print a starter configuration to stdout."""
    typer.echo("# Torrent Manager configuration. Every value here is a default,")
    typer.echo("# so an empty file behaves exactly like this one.")
    typer.echo("#")
    typer.echo("# Any setting can also be given as an environment variable:")
    typer.echo("#   server.listen  ->  TM_SERVER_LISTEN")
    typer.echo("#")
    typer.echo("# Instances, trackers and Prowlarr are NOT here: they are")
    typer.echo("# operational state and live in the database.")
    typer.echo("")
    typer.echo(_to_yaml(Config()))


# ── secret ───────────────────────────────────────────────────────────────


@secret_app.command("show")
def show_secret(ctx: typer.Context) -> None:
    """Report where the encryption key came from. Never prints the key."""
    state = state_of(ctx)
    cfg = state.cfg
    try:
        _, source = secret.resolve(
            cfg.security.secret_key, cfg.security.secret_key_file, cfg.database.path
        )
    except secret.SecretError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_FAILURE) from err
    typer.echo(f"key source: {source}")


@secret_app.command("rotate")
def rotate_secret(ctx: typer.Context) -> None:
    """Re-encrypt every stored credential under a new key.

    The old key file is backed up first: a rotation that loses the old key
    before the new one is written loses every credential.
    """
    state = state_of(ctx)
    cfg = state.cfg
    confirm(state, "Re-encrypt every stored credential under a new key?")

    async def body() -> None:
        key_path = Path(cfg.database.path + ".key")
        async with open_store(cfg) as store:
            new_key = secret.generate_key()
            rotated = await store.rotate_secrets(secret.Box(new_key))

            if key_path.exists():
                backup = key_path.with_suffix(key_path.suffix + ".old")
                shutil.copy2(key_path, backup)
                typer.echo(f"previous key backed up to {backup}", err=True)
            key_path.write_text(secret.encode(new_key) + "\n")
            key_path.chmod(0o600)
        typer.echo(f"rotated {rotated} credential(s); key written to {key_path}")

    run(body)


# ── doctor ───────────────────────────────────────────────────────────────


@app.command()
def doctor(ctx: typer.Context) -> None:
    """Check the environment, the database and the stored credentials."""
    state = state_of(ctx)
    cfg = state.cfg
    problems: list[str] = []
    warnings: list[str] = []

    def ok(label: str, detail: str = "") -> None:
        typer.echo(f"  ok    {label}{('  ' + detail) if detail else ''}")

    def warn(label: str, detail: str) -> None:
        typer.echo(f"  warn  {label}  {detail}")
        warnings.append(label)

    def bad(label: str, detail: str) -> None:
        typer.echo(f"  FAIL  {label}  {detail}")
        problems.append(label)

    async def body() -> None:
        typer.echo(f"torrent-manager {__version__}, python {sys.version.split()[0]}")
        typer.echo(f"config: {locate(state.config_path) or '(defaults)'}")
        typer.echo("")

        # The database, and the two things about it that are deployment
        # properties rather than guarantees.
        try:
            async with open_store(cfg, migrate=False) as store:
                status = await store.schema_status()
                if status.pending:
                    warn("schema", f"{len(status.pending)} migration(s) pending; run `tm migrate`")
                else:
                    ok("schema", f"version {status.applied}")

                options = await store.fetch_all("PRAGMA compile_options")
                if any("FTS5" in row[0].upper() for row in options):
                    ok("fts5", "available")
                else:
                    # The Go build linked a pure-Go SQLite with FTS5
                    # compiled in; Python uses the system libsqlite3, so
                    # this is now something to check rather than assume.
                    bad("fts5", "system libsqlite3 lacks FTS5; torrent search will not work")

                journal = await store.fetch_value("PRAGMA journal_mode")
                if str(journal).lower() == "wal":
                    ok("journal", "wal")
                else:
                    warn("journal", f"{journal}, expected wal")

                ok("database", f"{cfg.database.path}  {format_bytes(await store.database_size())}")

                # The checks below read tables the migrations create, so on
                # an unmigrated database they would fail with "no such
                # table" — which says nothing about the actual problem.
                if status.pending:
                    warn("checks", "skipped until the schema is up to date")
                else:
                    await _check_account(store, ok, warn)
                    await _check_credentials(store, ok, bad)
                    await _check_prowlarr(store, ok, warn)
        except Exception as err:
            bad("database", str(err))

        available = load_migrations()
        ok("migrations", f"{len(available)} bundled")

        if not cfg.server.tls.enabled and not cfg.server.listen.startswith(
            ("127.0.0.1", "localhost")
        ):
            warn("tls", "listening off-host without TLS; put it behind a reverse proxy")
        else:
            ok("tls", "enabled" if cfg.server.tls.enabled else "not needed (localhost)")

        typer.echo("")
        if problems:
            typer.echo(f"{len(problems)} problem(s): {', '.join(problems)}", err=True)
            raise typer.Exit(EXIT_FAILURE)
        if warnings:
            # Exit 2 means "nothing is broken, but look at this", which is
            # what lets a monitoring script treat the two differently.
            typer.echo(f"{len(warnings)} warning(s): {', '.join(warnings)}", err=True)
            raise typer.Exit(EXIT_WARNINGS)
        typer.echo("no problems found")

    run(body)


Reporter = Callable[..., None]


async def _check_account(store: Store, ok: Reporter, warn: Reporter) -> None:
    if await store.has_user():
        ok("account", f"{(await store.get_user()).username}")
    else:
        warn("account", "no password set; run `tm user set-password`")


async def _check_credentials(store: Store, ok: Reporter, bad: Reporter) -> None:
    instances = await store.list_instances()
    broken = [i.name for i in instances if i.undecryptable]
    if broken:
        bad("credentials", f"unreadable for: {', '.join(broken)}; re-enter them")
    else:
        ok("credentials", f"{len(instances)} instance(s) readable")


async def _check_prowlarr(store: Store, ok: Reporter, warn: Reporter) -> None:
    try:
        cfg = await store.get_prowlarr()
    except NotFoundError:
        ok("prowlarr", "not configured (optional)")
        return
    if cfg.undecryptable:
        warn("prowlarr", "stored API key cannot be read; re-enter it")
    elif cfg.last_error:
        warn("prowlarr", f"last sync failed: {cfg.last_error}")
    else:
        ok("prowlarr", f"last synced {format_ago(cfg.last_sync_at)}")


@app.command()
def stats(ctx: typer.Context) -> None:
    """Print the dashboard summary."""
    state = state_of(ctx)

    async def body() -> None:
        async with open_store(state.cfg) as store:
            summary = await store.stats()
        if state.output == "json":
            import json

            typer.echo(json.dumps(summary.as_json(), indent=2))
            return
        typer.echo(f"torrents:     {summary.torrents} ({format_bytes(summary.size_bytes)})")
        typer.echo(f"uploaded:     {format_bytes(summary.uploaded)}")
        typer.echo(f"downloaded:   {format_bytes(summary.downloaded)}")
        typer.echo(f"instances:    {summary.instances_up}/{summary.instances} up")
        typer.echo(f"trackers:     {summary.trackers}")
        typer.echo(f"cross-seeded: {summary.cross_seeded}")
        typer.echo(f"unregistered: {summary.unregistered}")
        typer.echo(f"stale:        {summary.stale}")
        for group, count in sorted(summary.by_group.items()):
            typer.echo(f"  {group:<12} {count}")

    run(body)
