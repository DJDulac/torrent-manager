"""The ``tm`` command surface.

One Typer app with the global options on the root callback, matching the
Go build's flag set so existing scripts and muscle memory keep working.
Each subcommand module registers itself here.
"""

from __future__ import annotations

import sys
from dataclasses import dataclass, field
from typing import Annotated

import typer

from tm import build_revision
from tm import version as tm_version
from tm.config import Config, ConfigError
from tm.config import load as load_config
from tm.logging import configure as configure_logging

# Exit codes, as documented in docs/cli.md. A script keying on these is the
# reason they are a contract rather than an implementation detail.
EXIT_OK = 0
EXIT_FAILURE = 1
#: Warnings only (`doctor`), or partial success on a multi-instance action.
EXIT_WARNINGS = 2
#: Configuration or validation error, including "no such thing".
EXIT_CONFIG = 3
#: Authentication rejected by an instance or by Prowlarr.
EXIT_AUTH = 4
#: An instance could not be reached.
EXIT_UNREACHABLE = 5
EXIT_INTERRUPTED = 130


@dataclass
class State:
    """What the root callback resolved, handed to every subcommand."""

    config_path: str = ""
    db_override: str = ""
    output: str = "table"
    no_color: bool = False
    assume_yes: bool = False
    cfg: Config = field(default_factory=Config)


app = typer.Typer(
    name="tm",
    help="One view and one control plane over torrents across qBittorrent instances and trackers.",
    no_args_is_help=True,
    add_completion=True,
    context_settings={"help_option_names": ["-h", "--help"]},
)


def _version_string() -> str:
    revision = build_revision()
    short = revision[:12] if revision != "none" else revision
    return f"tm {tm_version()} (commit {short}, python {sys.version.split()[0]})"


def _show_version(value: bool) -> None:
    if value:
        typer.echo(_version_string())
        raise typer.Exit(EXIT_OK)


@app.callback()
def root(
    ctx: typer.Context,
    config: Annotated[
        str, typer.Option("--config", "-c", help="path to config.yaml", envvar="TM_CONFIG")
    ] = "",
    db: Annotated[str, typer.Option("--db", help="override database.path")] = "",
    log_level: Annotated[str, typer.Option("--log-level", help="override log.level")] = "",
    log_format: Annotated[str, typer.Option("--log-format", help="override log.format")] = "",
    output: Annotated[str, typer.Option("--output", "-o", help="table | json | csv")] = "table",
    no_color: Annotated[bool, typer.Option("--no-color", envvar="NO_COLOR")] = False,
    assume_yes: Annotated[
        bool, typer.Option("--yes", "-y", help="do not prompt for confirmation")
    ] = False,
    _version: Annotated[
        bool,
        typer.Option("--version", callback=_show_version, is_eager=True, help="print the version"),
    ] = False,
) -> None:
    """Resolve configuration and logging once, for every subcommand."""
    if output not in ("table", "json", "csv"):
        typer.echo(f"tm: --output must be table, json or csv (got {output!r})", err=True)
        raise typer.Exit(EXIT_CONFIG)

    try:
        cfg = load_config(config)
    except ConfigError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_CONFIG) from err

    if db:
        cfg.database.path = db
    if log_level:
        cfg.log.level = log_level
    if log_format:
        cfg.log.format = log_format

    configure_logging(cfg.log, no_color=no_color)

    ctx.obj = State(
        config_path=config,
        db_override=db,
        output=output,
        no_color=no_color,
        assume_yes=assume_yes,
        cfg=cfg,
    )


@app.command()
def version() -> None:
    """Print version, commit and runtime."""
    typer.echo(_version_string())


def _register_subcommands() -> None:
    """Import the subcommand modules for their registration side effects.

    Done at call time rather than at module import, because each of them
    imports this module back for `app` and the decorators.
    """
    from tm.cli import (  # noqa: F401
        backup,
        content,
        crossseed,
        demo,
        doctor,
        instance,
        library,
        migrate,
        serve,
        torrent,
        tracker,
        user,
    )


def main() -> None:
    """Console-script entry point."""
    _register_subcommands()
    app()


__all__ = [
    "EXIT_AUTH",
    "EXIT_CONFIG",
    "EXIT_FAILURE",
    "EXIT_INTERRUPTED",
    "EXIT_OK",
    "EXIT_UNREACHABLE",
    "EXIT_WARNINGS",
    "State",
    "app",
    "main",
]
