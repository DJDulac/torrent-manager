"""Shared plumbing for the subcommands: opening the store, and running an
async body from a synchronous Typer callback."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Callable, Coroutine
from contextlib import asynccontextmanager
from typing import Any

import typer

from tm import secret
from tm.action import ValidationFailed
from tm.cli import (
    EXIT_AUTH,
    EXIT_CONFIG,
    EXIT_FAILURE,
    EXIT_INTERRUPTED,
    EXIT_UNREACHABLE,
    State,
)
from tm.config import Config
from tm.indexer import NotConfiguredError
from tm.prowlarr import UnauthorisedError as ProwlarrUnauthorised
from tm.qbit import BannedError, QbitError, UnauthorisedError
from tm.sites import SiteError
from tm.store import DuplicateError, InvalidError, NotFoundError, Store, StoreError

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
    except (typer.Exit, typer.Abort):
        # typer.Exit subclasses RuntimeError, so the broad handler below
        # would swallow a deliberate exit code and report it as a generic
        # failure — collapsing every documented code onto 1.
        raise
    except KeyboardInterrupt:
        raise typer.Exit(EXIT_INTERRUPTED) from None
    except (UnauthorisedError, BannedError, ProwlarrUnauthorised) as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_AUTH) from err
    except SiteError as err:
        # A tracker site: refused credentials are an auth problem, an
        # unreachable site a reachability one, as for an instance.
        typer.echo(f"tm: {err}", err=True)
        if err.reason in ("auth", "captcha", "two_factor", "blocked"):
            raise typer.Exit(EXIT_AUTH) from err
        if err.reason in ("network", "http"):
            raise typer.Exit(EXIT_UNREACHABLE) from err
        raise typer.Exit(EXIT_FAILURE) from err
    except QbitError as err:
        # Anything else from an instance is a reachability problem, which is
        # a different thing for a script to retry than a bad password.
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_UNREACHABLE) from err
    except (
        NotFoundError,
        DuplicateError,
        InvalidError,
        ValidationFailed,
        NotConfiguredError,
    ) as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_CONFIG) from err
    except (StoreError, secret.SecretError) as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_FAILURE) from err
    except Exception as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_FAILURE) from err


def confirm(state: State, prompt: str) -> None:
    """Ask before something irreversible, unless --yes was given."""
    if state.assume_yes:
        return
    if not typer.confirm(prompt):
        typer.echo("aborted", err=True)
        raise typer.Exit(EXIT_CONFIG)


def as_json(value: Any) -> Any:
    """Render a model or dataclass for --output json."""
    if hasattr(value, "model_dump"):
        return value.model_dump()
    if hasattr(value, "as_json"):
        return value.as_json()
    return value
