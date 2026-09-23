"""``tm user``: the single built-in account."""

from __future__ import annotations

import asyncio
import sys
from typing import Annotated

import typer

from tm import secret
from tm.auth import Manager, WeakPasswordError
from tm.cli import EXIT_CONFIG, EXIT_FAILURE, State, app
from tm.store import Store

user_app = typer.Typer(help="Manage the single built-in account.", no_args_is_help=True)
app.add_typer(user_app, name="user")


@user_app.command("set-password")
def set_password(
    ctx: typer.Context,
    username: Annotated[str, typer.Option("--username", "-u")] = "admin",
) -> None:
    """Set the login password, ending every existing session."""
    state: State = ctx.obj
    cfg = state.cfg

    password = typer.prompt("New password", hide_input=True)
    # Only confirm on a terminal: piping a password in would otherwise read
    # the second line of the pipe and never match.
    if sys.stdin.isatty():
        again = typer.prompt("Repeat password", hide_input=True)
        if password != again:
            typer.echo("tm: passwords do not match", err=True)
            raise typer.Exit(EXIT_CONFIG)

    async def run() -> None:
        key, _ = secret.resolve(
            cfg.security.secret_key, cfg.security.secret_key_file, cfg.database.path
        )
        async with await Store.open(cfg.database.path, box=secret.Box(key)) as store:
            await Manager(store, cfg.security).set_password(username, password)

    try:
        asyncio.run(run())
    except WeakPasswordError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_CONFIG) from err
    except Exception as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_FAILURE) from err
    typer.echo(f"password set for {username}; all sessions ended")
