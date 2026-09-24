"""``tm serve``: the HTTP server."""

from __future__ import annotations

import asyncio
import sys
from collections.abc import Callable, Coroutine
from datetime import datetime
from pathlib import Path
from typing import Annotated, Any

import typer
import uvicorn

from tm import __version__, build_revision, metrics, secret
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.auth import Manager
from tm.cli import EXIT_FAILURE, State, app
from tm.config import Config
from tm.content import Scanner
from tm.indexer import NotConfiguredError
from tm.indexer import Service as IndexerService
from tm.library.lookup import TmdbLookup
from tm.library.worker import LibrarySync
from tm.logging import get
from tm.poller import Maintenance, Poller, RiskRunner
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Store
from tm.upload import Service as UploadService


def _periodic_sync(indexer: IndexerService, cfg: Config) -> Callable[[], Coroutine[Any, Any, None]]:
    """Re-sync Prowlarr on a slow cadence.

    Indexer definitions change rarely, so this is hourly rather than
    frequent, and a failure is logged and retried rather than fatal:
    Prowlarr is optional throughout.
    """
    log = get("prowlarr-sync")

    async def run() -> None:
        # Long enough after startup that the first poll is not competing
        # with it for the writer.
        await asyncio.sleep(60)
        while True:
            try:
                result = await indexer.sync()
            except NotConfiguredError:
                # Nothing to do, and nothing worth logging every hour.
                pass
            except asyncio.CancelledError:
                raise
            except Exception as err:
                log.warning("periodic prowlarr sync failed", error=str(err))
            else:
                if not result.ok:
                    log.warning("periodic prowlarr sync partly failed", failed=len(result.failed))
            await asyncio.sleep(3600)

    return run


async def _open_store(cfg: Config) -> tuple[Store, str]:
    key, source = secret.resolve(
        cfg.security.secret_key, cfg.security.secret_key_file, cfg.database.path
    )
    store = await Store.open(
        cfg.database.path,
        busy_timeout=cfg.database.busy_timeout.total_seconds(),
        box=secret.Box(key),
    )
    return store, source


def _warn_if_exposed(cfg: Config, log: Any) -> None:
    """A service reachable off-host without TLS is worth one line of warning.

    It holds every tracker passkey you own, and the session cookie is the
    only thing between a passer-by and all of them.
    """
    host = cfg.server.listen.rsplit(":", 1)[0]
    local = host in ("127.0.0.1", "localhost", "::1", "[::1]")
    if not local and not cfg.server.tls.enabled:
        log.warning(
            "listening off-host without TLS; put it behind a reverse proxy that terminates TLS",
            listen=cfg.server.listen,
        )


@app.command()
def serve(
    ctx: typer.Context,
    listen: Annotated[str, typer.Option("--listen", help="override server.listen")] = "",
    no_poll: Annotated[
        bool, typer.Option("--no-poll", help="serve cached data without contacting instances")
    ] = False,
    no_metrics: Annotated[bool, typer.Option("--no-metrics")] = False,
) -> None:
    """Run the HTTP server."""
    state: State = ctx.obj
    cfg = state.cfg
    if listen:
        cfg.server.listen = listen
    if no_metrics:
        cfg.metrics.enabled = False

    log = get("serve")
    metrics.set_build_info(__version__, build_revision(), sys.version.split()[0])
    metrics.mark_started()

    async def run() -> None:
        store, key_source = await _open_store(cfg)
        log.info("database open", path=cfg.database.path, key=key_source)

        if not await store.has_user():
            log.warning("no account configured; run `tm user set-password` before signing in")
        _warn_if_exposed(cfg, log)

        # Seeded with the store's revision so a client reconnecting from
        # before a restart is told to resync rather than trusted.
        hub = Hub(start_revision=store.revision)
        clients = Pool()
        scanner = Scanner(store, hub, clients, cfg.content, cfg.poll.timeout.total_seconds())
        pollers = Poller(store, hub, clients, cfg.poll)
        risk = RiskRunner(store, hub)
        maintenance = Maintenance(store, cfg.database)
        library = LibrarySync(store)
        # Posters are cached beside the database: tm.db → tm-posters/.
        database = Path(cfg.database.path)
        tmdb = TmdbLookup(store, database.parent / f"{database.stem}-posters")
        deps = Deps(
            store=store,
            auth=Manager(store, cfg.security, cfg.server.trusted_proxies),
            hub=hub,
            clients=clients,
            config=cfg,
            version=__version__,
            commit=build_revision(),
            started=datetime.now(),
            actions=Dispatcher(store, clients, hub, cfg.actions, cfg.poll),
            indexer=IndexerService(store),
            content=scanner,
            upload=UploadService(store, clients, cfg.poll.timeout.total_seconds(), __version__),
            library=library,
            tmdb=tmdb,
        )
        # Maintenance and the library sync run even with --no-poll: both are
        # about the database, not the instances.
        workers = [("maintenance", maintenance.run), ("library-sync", library.run)]
        if no_poll:
            log.warning("polling disabled; serving cached data only")
        else:
            workers += [
                ("poller", pollers.run),
                ("risk", risk.run),
                ("content-scan", scanner.run),
                ("prowlarr-sync", _periodic_sync(deps.indexer, cfg)),
                # Reaches out to TMDB, so it stops with the other outbound
                # workers under --no-poll.
                ("tmdb-lookup", tmdb.run),
            ]
        application = create_app(deps, own_resources=True, workers=workers)
        host, _, port = cfg.server.listen.rpartition(":")
        server = uvicorn.Server(
            uvicorn.Config(
                application,
                host=host.strip("[]") or "127.0.0.1",
                port=int(port or 8080),
                log_config=None,
                access_log=False,
                timeout_graceful_shutdown=int(cfg.server.shutdown_grace.total_seconds()),
                ssl_certfile=cfg.server.tls.cert_file or None,
                ssl_keyfile=cfg.server.tls.key_file or None,
            )
        )
        log.info("listening", addr=cfg.server.listen, tls=cfg.server.tls.enabled)
        # Cleanup lives in the application lifespan, which uvicorn awaits as
        # part of its shutdown; a `finally` here would be skipped, because
        # SIGTERM cancels this very task.
        await server.serve()

    try:
        asyncio.run(run())
    except KeyboardInterrupt:
        pass
    except Exception as err:
        log.error("server failed", error=str(err))
        raise typer.Exit(EXIT_FAILURE) from err
