"""The HTTP application."""

from __future__ import annotations

import asyncio
import secrets
import time
from collections.abc import AsyncIterator, Callable, Coroutine, Sequence
from contextlib import asynccontextmanager, suppress
from typing import Any

from fastapi import FastAPI, Request
from fastapi.responses import Response
from prometheus_client import CONTENT_TYPE_LATEST, generate_latest
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.routing import Route

from tm import logging as tm_logging
from tm import metrics
from tm.api import crossseed, features, library, routes
from tm.api.deps import Deps
from tm.api.errors import install_handlers
from tm.api.static import static_handler

__all__ = ["Deps", "create_app"]


class _RequestContext(BaseHTTPMiddleware):
    """Assign a request id, log the outcome, record the metrics.

    The id is echoed in every error body, so a screenshot of a failure is
    enough to find the log line.
    """

    async def dispatch(self, request: Request, call_next: Any) -> Response:
        request_id = secrets.token_hex(8)
        request.state.request_id = request_id
        log = tm_logging.get("api").bind(request_id=request_id)

        started = time.perf_counter()
        try:
            response = await call_next(request)
        except Exception:
            metrics.http_requests.labels(
                route=_route_of(request), method=request.method, status="500"
            ).inc()
            raise
        duration = time.perf_counter() - started

        route = _route_of(request)
        metrics.http_requests.labels(
            route=route, method=request.method, status=str(response.status_code)
        ).inc()
        metrics.http_duration.labels(route=route, method=request.method).observe(duration)
        response.headers["X-Request-Id"] = request_id

        if response.status_code >= 500:
            log.error("request failed", path=request.url.path, status=response.status_code)
        elif response.status_code >= 400:
            log.debug("request rejected", path=request.url.path, status=response.status_code)
        return response


def _route_of(request: Request) -> str:
    """The route *template*, not the concrete path.

    Labelling metrics with the path would create one time series per
    infohash, which is how a Prometheus instance falls over.
    """
    route = request.scope.get("route")
    path = getattr(route, "path", None)
    return str(path) if path else "other"


def create_app(
    deps: Deps,
    *,
    own_resources: bool = False,
    workers: Sequence[tuple[str, Callable[[], Coroutine[Any, Any, None]]]] = (),
) -> FastAPI:
    """Build the application around an already-wired set of dependencies.

    With ``own_resources``, the application closes the store, the client
    pool and the hub on shutdown. `tm serve` sets it; tests do not, because
    their fixtures own those objects.

    ``workers`` are background loops started with the app and cancelled
    with it. They live in the lifespan rather than beside `serve()` for the
    same reason the teardown does: a SIGTERM cancels the task running the
    server, and anything hanging off that task never gets to finish.
    """
    log = tm_logging.get("serve")

    @asynccontextmanager
    async def lifespan(_: FastAPI) -> AsyncIterator[None]:
        tasks: list[asyncio.Task[None]] = [
            asyncio.create_task(fn(), name=name) for name, fn in workers
        ]
        for name, _fn in workers:
            log.info("worker started", worker=name)
        try:
            yield
        finally:
            for task in tasks:
                task.cancel()
            for task in tasks:
                with suppress(asyncio.CancelledError, Exception):
                    await task
            if own_resources:
                await deps.aclose()

    app = FastAPI(
        title="Torrent Manager",
        version=deps.version,
        docs_url=None,
        redoc_url=None,
        openapi_url=None,
        lifespan=lifespan,
    )
    app.state.deps = deps
    app.add_middleware(_RequestContext)
    install_handlers(app)

    app.include_router(routes.public)
    app.include_router(routes.read)
    app.include_router(routes.write)
    app.include_router(features.read)
    app.include_router(features.write)
    app.include_router(library.read)
    app.include_router(library.write)
    app.include_router(crossseed.read)
    app.include_router(crossseed.write)

    if deps.config.metrics.enabled and not deps.config.metrics.listen:

        async def metrics_endpoint(_: Request) -> Response:
            return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)

        app.router.routes.append(Route(deps.config.metrics.path, metrics_endpoint, methods=["GET"]))

    # The frontend catch-all goes last, so it never shadows an API route.
    app.router.routes.append(Route("/{path:path}", static_handler, methods=["GET", "HEAD"]))
    return app
