"""The HTTP routes.

Read endpoints require a session; writes require a session *and* the CSRF
header. Routes whose backing module is not ported yet raise
``NotImplementedYetError``, which answers 501 with a clear message — an
honest answer beats a 404 that looks like a routing bug.
"""

from __future__ import annotations

import time
from typing import Annotated, Any

from fastapi import APIRouter, Depends, Request, Response
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, ConfigDict

from tm import auth as tm_auth
from tm.api.deps import Deps, deps_of, require_csrf, require_session
from tm.api.errors import NotImplementedYetError, ValidationError
from tm.api.params import parse_filter
from tm.models import Instance, Policy, TorrentRef, Tracker
from tm.qbit import Config as QbitConfig
from tm.sse import parse_last_event_id
from tm.store import Filter

__all__ = ["public", "read", "write"]

DepsDep = Annotated[Deps, Depends(deps_of)]

#: Unauthenticated: liveness and the login form's own endpoints.
public = APIRouter(prefix="/api/v1")
#: Authenticated reads.
read = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session)])
#: Authenticated writes, CSRF-guarded.
write = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session), Depends(require_csrf)])


def items(values: list[Any]) -> dict[str, Any]:
    """The list envelope. Never ``null``: the frontend iterates it directly."""
    return {"items": values}


class Body(BaseModel):
    """Request bodies reject unknown fields, so a typo in a client is an
    error rather than a silently ignored option."""

    model_config = ConfigDict(extra="forbid")


# ── Health ───────────────────────────────────────────────────────────────


@public.get("/healthz")
async def healthz() -> dict[str, str]:
    return {"status": "ok"}


@public.get("/readyz")
async def readyz(deps: DepsDep) -> dict[str, Any]:
    await deps.store.fetch_value("SELECT 1")
    return {"status": "ready", "schema": await deps.store.schema_version()}


# ── Auth ─────────────────────────────────────────────────────────────────


class LoginBody(Body):
    username: str
    password: str


def _set_cookie(
    response: Response, deps: Deps, name: str, value: str, ttl: int, http_only: bool
) -> None:
    response.set_cookie(
        name,
        value,
        max_age=ttl,
        path="/",
        httponly=http_only,
        secure=deps.config.security.cookie_secure,
        samesite=deps.auth.same_site,  # type: ignore[arg-type]
    )


@public.post("/auth/login")
async def login(
    body: LoginBody, request: Request, response: Response, deps: DepsDep
) -> dict[str, Any]:
    ip = tm_auth.client_ip(
        request.client.host if request.client else "",
        request.headers.get("x-forwarded-for", ""),
        deps.config.server.trusted_proxies,
    )
    token, csrf, ttl = await deps.auth.login(
        body.username, body.password, ip, request.headers.get("user-agent", "")
    )
    _set_cookie(response, deps, tm_auth.SESSION_COOKIE, token, ttl, http_only=True)
    # The CSRF cookie is deliberately readable by scripts: the double-submit
    # pattern needs the page to echo it back in a header.
    _set_cookie(response, deps, tm_auth.CSRF_COOKIE, csrf, ttl, http_only=False)
    return {"username": body.username}


@public.post("/auth/logout")
async def logout(request: Request, response: Response, deps: DepsDep) -> dict[str, bool]:
    await deps.auth.logout(request.cookies.get(tm_auth.SESSION_COOKIE, ""))
    for name in (tm_auth.SESSION_COOKIE, tm_auth.CSRF_COOKIE):
        response.delete_cookie(name, path="/")
    return {"ok": True}


@public.get("/auth/session")
async def session(request: Request, deps: DepsDep) -> dict[str, Any]:
    live = await deps.auth.authenticate(request.cookies.get(tm_auth.SESSION_COOKIE, ""))
    return {"username": live.username, "expires_at": live.expires_at}


@public.get("/auth/status")
async def auth_status(deps: DepsDep) -> dict[str, bool]:
    """Whether an account exists, so the UI can show a setup prompt rather
    than a login form nothing can satisfy."""
    return {"configured": await deps.store.has_user()}


class PasswordBody(Body):
    current: str
    next: str


@write.post("/auth/password")
async def change_password(body: PasswordBody, deps: DepsDep) -> dict[str, bool]:
    await deps.auth.change_password(body.current, body.next)
    return {"ok": True}


# ── Torrents ─────────────────────────────────────────────────────────────


@read.get("/torrents")
async def list_torrents(request: Request, deps: DepsDep) -> dict[str, Any]:
    page = await deps.store.query_torrents(parse_filter(request.query_params))
    return {
        "items": [t.model_dump() for t in page.items],
        "next_cursor": page.next_cursor,
        "total": page.total,
        "revision": page.revision,
    }


@read.get("/torrents/{instance}/{torrent_hash}")
async def get_torrent(instance: int, torrent_hash: str, deps: DepsDep) -> dict[str, Any]:
    torrent = await deps.store.get_torrent(TorrentRef(instance=instance, hash=torrent_hash))
    announces = await deps.store.torrent_trackers(torrent.ref)
    return {"torrent": torrent.model_dump(), "trackers": [a.model_dump() for a in announces]}


class NoteBody(Body):
    body: str = ""


@write.put("/torrents/{instance}/{torrent_hash}/note")
async def set_note(
    instance: int, torrent_hash: str, body: NoteBody, deps: DepsDep
) -> dict[str, bool]:
    ref = TorrentRef(instance=instance, hash=torrent_hash)
    await deps.store.get_torrent(ref)  # 404 before writing an orphan note
    await deps.store.set_note(ref, body.body)
    return {"ok": True}


@read.get("/torrents/{instance}/{torrent_hash}/files")
async def torrent_files(instance: int, torrent_hash: str, deps: DepsDep) -> dict[str, Any]:
    client = await _client_for(deps, instance)
    return items(await client.files(torrent_hash))


@read.get("/torrents/{instance}/{torrent_hash}/peers")
async def torrent_peers(instance: int, torrent_hash: str, deps: DepsDep) -> dict[str, Any]:
    client = await _client_for(deps, instance)
    return await client.peers(torrent_hash)


async def _client_for(deps: Deps, instance_id: int) -> Any:
    instance = await deps.store.get_instance(instance_id)
    if instance.undecryptable:
        raise ValidationError(
            f"instance {instance.name!r} has an unreadable password; re-enter it in settings"
        )
    return await deps.clients.get(
        instance.id,
        QbitConfig(
            base_url=instance.base_url,
            username=instance.username,
            password=instance.password,
            tls_skip_verify=instance.tls_skip_verify,
            timeout=deps.config.poll.timeout.total_seconds(),
        ),
    )


# ── Instances ────────────────────────────────────────────────────────────


class InstanceBody(Body):
    name: str
    base_url: str
    username: str = ""
    password: str = ""
    enabled: bool = True
    poll_interval: int = 0
    allowed_paths: list[str] = []
    tls_skip_verify: bool = False


@read.get("/instances")
async def list_instances(deps: DepsDep) -> dict[str, Any]:
    return items([i.model_dump() for i in await deps.store.list_instances()])


@write.post("/instances", status_code=201)
async def create_instance(body: InstanceBody, deps: DepsDep) -> dict[str, Any]:
    created = await deps.store.create_instance(Instance(**body.model_dump()))
    return created.model_dump()


@write.put("/instances/{instance_id}")
async def update_instance(instance_id: int, body: InstanceBody, deps: DepsDep) -> dict[str, Any]:
    existing = await deps.store.get_instance(instance_id)
    updated = Instance(id=existing.id, **body.model_dump())
    await deps.store.update_instance(updated)
    await deps.clients.drop(instance_id)
    return (await deps.store.get_instance(instance_id)).model_dump()


@write.delete("/instances/{instance_id}")
async def delete_instance(instance_id: int, request: Request, deps: DepsDep) -> dict[str, bool]:
    purge = (request.query_params.get("purge_history") or "").lower() in ("1", "true", "yes")
    await deps.store.delete_instance(instance_id, purge_history=purge)
    await deps.clients.drop(instance_id)
    return {"ok": True}


@write.post("/instances/{instance_id}/test")
async def test_instance(instance_id: int, deps: DepsDep) -> dict[str, Any]:
    """Prove the credentials work for reads, not just for login."""
    client = await _client_for(deps, instance_id)
    await client.login()
    count = await client.torrent_count()
    api_version, app_version = client.versions
    return {"ok": True, "torrents": count, "api_version": api_version, "app_version": app_version}


@read.get("/instances/{instance_id}/preferences")
async def instance_preferences(instance_id: int, deps: DepsDep) -> dict[str, Any]:
    client = await _client_for(deps, instance_id)
    return await client.preferences()


# ── Trackers ─────────────────────────────────────────────────────────────


class TrackerBody(Body):
    slug: str
    name: str
    site_url: str = ""
    hosts: list[str] = []


@read.get("/trackers")
async def list_trackers(deps: DepsDep) -> dict[str, Any]:
    return items([t.model_dump() for t in await deps.store.list_trackers()])


@write.post("/trackers", status_code=201)
async def create_tracker(body: TrackerBody, deps: DepsDep) -> dict[str, Any]:
    tracker_id = await deps.store.upsert_tracker(
        Tracker(slug=body.slug, name=body.name, site_url=body.site_url)
    )
    for host in body.hosts:
        if host.strip():
            await deps.store.add_tracker_host(tracker_id, host)
    return (await deps.store.get_tracker(body.slug)).model_dump()


@write.put("/trackers/{slug}")
async def update_tracker(slug: str, body: TrackerBody, deps: DepsDep) -> dict[str, Any]:
    existing = await deps.store.get_tracker(slug)
    tracker_id = await deps.store.upsert_tracker(
        Tracker(slug=existing.slug, name=body.name, site_url=body.site_url)
    )
    for host in body.hosts:
        if host.strip():
            await deps.store.add_tracker_host(tracker_id, host)
    return (await deps.store.get_tracker(slug)).model_dump()


@write.delete("/trackers/{slug}")
async def delete_tracker(slug: str, deps: DepsDep) -> dict[str, bool]:
    await deps.store.delete_tracker(slug)
    return {"ok": True}


class PolicyBody(Body):
    min_seed_time: int | None = None
    min_ratio: float | None = None
    hnr_window: int | None = None
    target_ratio: float | None = None
    max_active: int | None = None
    require_both: bool = False
    notes: str = ""


@write.put("/trackers/{slug}/policy")
async def set_policy(slug: str, body: PolicyBody, deps: DepsDep) -> dict[str, Any]:
    tracker = await deps.store.get_tracker(slug)
    await deps.store.set_policy(tracker.id, Policy(**body.model_dump()))
    return (await deps.store.get_tracker(slug)).model_dump()


@read.get("/trackers/unattributed")
async def unattributed(deps: DepsDep) -> dict[str, Any]:
    return items(
        [{"host": h.host, "torrents": h.torrents} for h in await deps.store.unattributed_hosts()]
    )


@read.get("/trackers/{slug}/categories")
async def tracker_categories(slug: str, deps: DepsDep) -> dict[str, Any]:
    tracker = await deps.store.get_tracker(slug)
    return items([c.model_dump() for c in await deps.store.categories(tracker.id)])


@read.get("/trackers/{slug}/usage")
async def tracker_usage(slug: str, deps: DepsDep) -> dict[str, Any]:
    """What you actually hold on this tracker, by qBittorrent category."""
    await deps.store.get_tracker(slug)
    page = await deps.store.query_torrents(Filter(trackers=[slug], limit=1000))
    by_category: dict[str, dict[str, int]] = {}
    for torrent in page.items:
        entry = by_category.setdefault(torrent.category or "(none)", {"torrents": 0, "size": 0})
        entry["torrents"] += 1
        entry["size"] += torrent.size
    return items([{"category": name, **counts} for name, counts in sorted(by_category.items())])


class HostBody(Body):
    host: str


@write.post("/trackers/{slug}/hosts")
async def add_host(slug: str, body: HostBody, deps: DepsDep) -> dict[str, bool]:
    tracker = await deps.store.get_tracker(slug)
    await deps.store.add_tracker_host(tracker.id, body.host)
    return {"ok": True}


# ── Stats ────────────────────────────────────────────────────────────────


@read.get("/stats")
async def stats(deps: DepsDep) -> dict[str, Any]:
    instances = await deps.store.list_instances()
    page = await deps.store.query_torrents(Filter(limit=1))
    return {
        "torrents": page.total,
        "instances": len(instances),
        "instances_ok": sum(1 for i in instances if i.state == "ok"),
        "size_bytes": sum(i.size_bytes for i in instances),
        "up_speed": sum(i.up_speed for i in instances),
        "dl_speed": sum(i.dl_speed for i in instances),
        "trackers": len(await deps.store.list_trackers()),
        "sessions": await deps.store.count_sessions(),
        "revision": deps.store.revision,
        "uptime_s": int(time.time() - deps.started.timestamp()),
        "version": deps.version,
    }


# ── Events ───────────────────────────────────────────────────────────────


@read.get("/events")
async def events(request: Request, deps: DepsDep) -> StreamingResponse:
    """The SSE stream. Filters travel as ordinary query parameters, so a
    subscription is the same shape as the list request beside it."""
    f = parse_filter(request.query_params)
    last_id = parse_last_event_id(request.headers.get("last-event-id", ""))
    return StreamingResponse(
        deps.hub.stream(f, last_id),
        media_type="text/event-stream",
        headers={
            "Cache-Control": "no-cache",
            "Connection": "keep-alive",
            # nginx buffers text/event-stream by default, which turns a live
            # feed into a page that updates every few minutes.
            "X-Accel-Buffering": "no",
        },
    )


# ── Not ported yet ───────────────────────────────────────────────────────

#: Endpoints whose backing module has not been ported. Registered so the
#: frontend gets a clear 501 rather than a 404 that looks like a bug.
_PENDING = {
    "/overview": "the overview aggregate",
    "/search": "the Prowlarr indexer service",
    "/prowlarr": "the Prowlarr client",
    "/audit": "the audit store",
    "/content/groups": "the content scanner",
    "/content/scan": "the content scanner",
}


def _pending(path: str, what: str) -> None:
    async def handler() -> None:
        raise NotImplementedYetError(f"{path} needs {what}, which is not ported to Python yet")

    read.add_api_route(path, handler, methods=["GET"])


for _path, _what in _PENDING.items():
    _pending(_path, _what)


@write.post("/torrents/actions")
async def torrent_actions() -> None:
    raise NotImplementedYetError(
        "write actions need the action dispatcher, which is not ported to Python yet"
    )


@write.post("/torrents/preflight")
async def torrent_preflight() -> None:
    raise NotImplementedYetError(
        "preflight needs the action dispatcher, which is not ported to Python yet"
    )


@read.get("/torrents/{instance}/{torrent_hash}/history")
async def torrent_history(instance: int, torrent_hash: str) -> None:
    raise NotImplementedYetError("history needs the samples store, which is not ported yet")
