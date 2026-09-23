"""Shared plumbing for the subcommands: opening the store, and running an
async body from a synchronous Typer callback."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Coroutine
from contextlib import asynccontextmanager
from typing import Any

import typer

from tm import secret
from tm.cli import EXIT_ERROR, EXIT_NOT_FOUND, EXIT_USAGE, State
from tm.config import Config
from tm.store import DuplicateError, NotFoundError, Store, StoreError

__all__ = ["open_store", "run", "state_of"]


def state_of(ctx: typer.Context) -> State:
    state: State = ctx.obj
    return state


@asynccontextmanager
async def open_store(cfg: Config, *, migrate: bool = True) -> AsyncIterator[Store]:
    """Open the database with the encryption key resolved, and close it.

    Every subcommand goes through here so the key resolution order and the
    WAL checkpoint on close are identical to `tm serve`.
    """
    key, _ = secret.resolve(
        cfg.security.secret_key, cfg.security.secret_key_file, cfg.database.path
    )
    store = await Store.open(
        cfg.database.path,
        busy_timeout=cfg.database.busy_timeout.total_seconds(),
        box=secret.Box(key),
        migrate=migrate,
    )
    try:
        yield store
    finally:
        await store.close()


def run[T](body: Callable[[], Coroutine[Any, Any, T]]) -> T:
    """Run an async command body, mapping domain errors onto exit codes.

    Errors reach the operator as one line on stderr, never a traceback: a
    stack trace from a CLI tells them nothing they can act on.
    """
    try:
        return asyncio.run(body())
    except KeyboardInterrupt:
        raise typer.Exit(EXIT_ERROR) from None
    except NotFoundError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_NOT_FOUND) from err
    except DuplicateError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_USAGE) from err
    except (StoreError, secret.SecretError) as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_ERROR) from err
    except Exception as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_ERROR) from err


def confirm(state: State, prompt: str) -> None:
    """Ask before something irreversible, unless --yes was given."""
    if state.assume_yes:
        return
    if not typer.confirm(prompt):
        typer.echo("aborted", err=True)
        raise typer.Exit(EXIT_USAGE)


def as_json(value: Any) -> Any:
    """Render a model or dataclass for --output json."""
    if hasattr(value, "model_dump"):
        return value.model_dump()
    if hasattr(value, "as_json"):
        return value.as_json()
    return value
