"""``tm migrate``: schema status and application."""

from __future__ import annotations

import asyncio
from typing import Annotated

import typer

from tm.cli import EXIT_FAILURE, State, app
from tm.store import Store


@app.command()
def migrate(
    ctx: typer.Context,
    status: Annotated[
        bool, typer.Option("--status", help="report without changing anything")
    ] = False,
) -> None:
    """Apply pending schema migrations."""
    state: State = ctx.obj
    path = state.cfg.database.path

    async def run() -> None:
        # --status must not migrate the database it is reporting on.
        async with await Store.open(path, migrate=not status) as store:
            info = await store.schema_status()
            typer.echo(f"applied:   {info.applied}")
            typer.echo(f"available: {info.available}")
            if info.pending:
                typer.echo("pending:")
                for name in info.pending:
                    typer.echo(f"  {name}")
            else:
                typer.echo("pending:   none")

    try:
        asyncio.run(run())
    except Exception as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_FAILURE) from err
