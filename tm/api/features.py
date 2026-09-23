"""The routes that need the service layer: actions, search, Prowlarr,
content groups, prepared uploads, history and the overview."""

from __future__ import annotations

import time
from typing import Annotated, Any

from fastapi import APIRouter, Depends, Request, Response
from pydantic import Field

from tm import action as tm_action
from tm import indexer as tm_indexer
from tm import upload as tm_upload
from tm.api.deps import Deps, deps_of, require_csrf, require_session
from tm.api.errors import NotImplementedYetError, ValidationError
from tm.api.routes import Body, items
from tm.models import ContentDraft, TorrentRef, UploadTemplate
from tm.store import GroupFilter, NotFoundError, ProwlarrConfig

__all__ = ["read", "write"]

DepsDep = Annotated[Deps, Depends(deps_of)]

read = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session)])
write = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session), Depends(require_csrf)])


def _need(service: Any, what: str) -> Any:
    if service is None:
        raise NotImplementedYetError(f"{what} is not available in this build")
    return service


# ── Actions ──────────────────────────────────────────────────────────────


class RefBody(Body):
    instance: int
    hash: str


class ParamsBody(Body):
    category: str = ""
    tags: list[str] = Field(default_factory=list)
    path: str = ""
    enabled: bool | None = None
    delete_files: bool = False
    confirm: bool = False
    upload: int | None = None
    download: int | None = None
    ratio: float | None = None
    seeding_time: int | None = None
    to_instance: int = 0
    save_path: str = ""
    skip_checking: bool = False


class ActionBody(Body):
    action: str
    targets: list[RefBody]
    params: ParamsBody = Field(default_factory=ParamsBody)


@write.post("/torrents/actions")
async def torrent_actions(body: ActionBody, deps: DepsDep) -> dict[str, Any]:
    dispatcher: tm_action.Dispatcher = _need(deps.actions, "the action dispatcher")
    request = tm_action.Request(
        action=body.action,
        targets=[TorrentRef(instance=t.instance, hash=t.hash) for t in body.targets],
        params=tm_action.Params(**body.params.model_dump()),
        actor="ui",
    )
    return (await dispatcher.do(request)).as_json()


class PreflightBody(Body):
    targets: list[RefBody]


@write.post("/torrents/preflight")
async def torrent_preflight(body: PreflightBody, deps: DepsDep) -> dict[str, Any]:
    """What an action is about to affect, so a confirmation can name the
    blast radius rather than asking "are you sure?"."""
    dispatcher: tm_action.Dispatcher = _need(deps.actions, "the action dispatcher")
    refs = [TorrentRef(instance=t.instance, hash=t.hash) for t in body.targets]
    return (await dispatcher.inspect(refs)).as_json()


# ── History ──────────────────────────────────────────────────────────────


@read.get("/torrents/{instance}/{torrent_hash}/history")
async def torrent_history(
    instance: int, torrent_hash: str, request: Request, deps: DepsDep
) -> dict[str, Any]:
    ref = TorrentRef(instance=instance, hash=torrent_hash)
    await deps.store.get_torrent(ref)
    window = int(request.query_params.get("window") or 7 * 86400)
    samples = await deps.store.samples(ref, int(time.time()) - window)
    return items([s.model_dump(by_alias=True) for s in samples])


# ── Overview ─────────────────────────────────────────────────────────────


@read.get("/overview")
async def overview(request: Request, deps: DepsDep) -> dict[str, Any]:
    """The homepage aggregate: totals, per-tracker and per-instance
    breakdowns, recent activity and the scan's progress."""
    window = int(request.query_params.get("window") or 30 * 86400)
    since = int(time.time()) - window

    stats = await deps.store.stats()
    trackers = await deps.store.list_trackers()
    instances = await deps.store.list_instances()
    scan = await deps.store.scan_progress()
    audit = await deps.store.audit_summary(since)
    series = await deps.store.hourly_totals("instance", since)

    return {
        "stats": stats.as_json(),
        "trackers": [t.model_dump() for t in trackers],
        "instances": [i.model_dump() for i in instances],
        "content": scan.as_json(),
        "activity": audit.as_json(),
        "series": [p.as_json() for p in series],
        "unattributed": [
            {"host": h.host, "torrents": h.torrents}
            for h in (await deps.store.unattributed_hosts())[:10]
        ],
        "generated_at": int(time.time()),
    }


@read.get("/audit")
async def audit(request: Request, deps: DepsDep) -> dict[str, Any]:
    limit = int(request.query_params.get("limit") or 0)
    before = int(request.query_params.get("before") or 0)
    entries = await deps.store.audit(limit=limit, before_id=before)
    return items([e.model_dump() for e in entries])


# ── Prowlarr ─────────────────────────────────────────────────────────────


@read.get("/prowlarr")
async def get_prowlarr(deps: DepsDep) -> dict[str, Any]:
    try:
        return (await deps.store.get_prowlarr()).as_json()
    except NotFoundError:
        # Prowlarr is optional: "not set up" is a state the settings page
        # renders, not an error it reports.
        return {"configured": False}


class ProwlarrBody(Body):
    base_url: str
    api_key: str = ""
    enabled: bool = True


@write.put("/prowlarr")
async def set_prowlarr(body: ProwlarrBody, deps: DepsDep) -> dict[str, Any]:
    service: tm_indexer.Service = _need(deps.indexer, "the Prowlarr client")
    if body.api_key:
        # Verify before saving, so a wrong key is reported in the form
        # rather than in a log line nobody reads.
        await service.test(body.base_url, body.api_key)
    await deps.store.set_prowlarr(
        ProwlarrConfig(base_url=body.base_url, api_key=body.api_key, enabled=body.enabled)
    )
    return (await deps.store.get_prowlarr()).as_json()


@write.delete("/prowlarr")
async def delete_prowlarr(deps: DepsDep) -> dict[str, bool]:
    await deps.store.delete_prowlarr()
    return {"ok": True}


@write.post("/prowlarr/sync")
async def sync_prowlarr(deps: DepsDep) -> dict[str, Any]:
    service: tm_indexer.Service = _need(deps.indexer, "the Prowlarr client")
    return (await service.sync()).as_json()


@read.get("/search")
async def search(request: Request, deps: DepsDep) -> dict[str, Any]:
    service: tm_indexer.Service = _need(deps.indexer, "the Prowlarr client")
    query = request.query_params

    categories: list[int] = []
    for raw in query.getlist("cat"):
        for part in raw.split(","):
            if part.strip():
                try:
                    categories.append(int(part))
                except ValueError as err:
                    raise ValidationError(f"category {part!r} is not a number") from err

    trackers: list[str] = []
    for raw in query.getlist("tracker"):
        trackers += [p.strip() for p in raw.split(",") if p.strip()]

    try:
        result = await service.search(
            tm_indexer.SearchRequest(
                query=(query.get("q") or "").strip(),
                trackers=trackers,
                categories=categories,
                type=query.get("type") or "search",
                limit=int(query.get("limit") or 0),
            )
        )
    except ValueError as err:
        raise ValidationError(str(err)) from err
    return result.as_json()


# ── Content groups ───────────────────────────────────────────────────────


@read.get("/content/groups")
async def content_groups(request: Request, deps: DepsDep) -> dict[str, Any]:
    query = request.query_params
    page = await deps.store.content_groups(
        GroupFilter(
            min_hashes=int(query.get("min_hashes") or 0),
            missing_only=(query.get("missing") or "").lower() in ("1", "true", "yes"),
            query=(query.get("q") or "").strip(),
            tracker=(query.get("tracker") or "").strip(),
            limit=int(query.get("limit") or 0),
            cursor=query.get("cursor") or "",
        )
    )
    return page.as_json()


@read.get("/content/groups/{key}")
async def content_group(key: str, deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.content_group(key)).as_json()


@read.get("/content/scan")
async def content_scan(deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.scan_progress()).as_json()


@write.post("/content/scan/{command}")
async def content_scan_control(command: str, deps: DepsDep) -> dict[str, Any]:
    if command not in ("pause", "resume"):
        raise ValidationError(f"unknown scan command {command!r}")
    await deps.store.set_scan_paused(command == "pause")
    if command == "resume" and deps.content is not None:
        deps.content.trigger()
    return (await deps.store.scan_progress()).as_json()


@write.post("/content/rescan")
async def content_rescan(deps: DepsDep) -> dict[str, Any]:
    """Put every identity back in the queue.

    What a key-algorithm change needs, and the escape hatch when a scan
    went wrong.
    """
    count = await deps.store.rearm_content()
    if deps.content is not None:
        deps.content.trigger()
    return {"rearmed": count}


# ── Prepared uploads ─────────────────────────────────────────────────────


@read.get("/content/groups/{key}/draft")
async def get_draft(key: str, deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.content_draft(key)).model_dump()


class DraftBody(Body):
    title: str = ""
    mediainfo: str = ""
    nfo: str = ""
    screenshots: str = ""
    notes: str = ""


@write.put("/content/groups/{key}/draft")
async def save_draft(key: str, body: DraftBody, deps: DepsDep) -> dict[str, Any]:
    await deps.store.save_content_draft(ContentDraft(layout_key=key, **body.model_dump()))
    return (await deps.store.content_draft(key)).model_dump()


class PrepareBody(Body):
    tracker: str
    category: str = ""
    source: RefBody | None = None
    draft: DraftBody = Field(default_factory=DraftBody)
    save_draft: bool = True


def _prepare_request(key: str, body: PrepareBody) -> tm_upload.PrepareRequest:
    return tm_upload.PrepareRequest(
        layout_key=key,
        tracker=body.tracker,
        source=(
            TorrentRef(instance=body.source.instance, hash=body.source.hash)
            if body.source
            else None
        ),
        draft=ContentDraft(layout_key=key, **body.draft.model_dump()),
        category=body.category,
        save_draft=body.save_draft,
    )


@write.post("/content/groups/{key}/prepare")
async def prepare_upload(key: str, body: PrepareBody, deps: DepsDep) -> dict[str, Any]:
    service: tm_upload.Service = _need(deps.upload, "upload preparation")
    return (await service.prepare(_prepare_request(key, body))).as_json()


@read.get("/content/groups/{key}/torrent")
async def prepared_torrent(key: str, request: Request, deps: DepsDep) -> Response:
    """The rewritten .torrent itself.

    A GET so the browser can download it directly; it carries no secret the
    session does not already imply, and the announce URL inside is the
    operator's own.
    """
    service: tm_upload.Service = _need(deps.upload, "upload preparation")
    tracker = (request.query_params.get("tracker") or "").strip()
    if not tracker:
        raise ValidationError("a tracker is required")
    data, filename = await service.torrent(
        tm_upload.PrepareRequest(layout_key=key, tracker=tracker)
    )
    return Response(
        content=data,
        media_type="application/x-bittorrent",
        headers={"Content-Disposition": f'attachment; filename="{filename}"'},
    )


# ── Per-tracker upload rules ─────────────────────────────────────────────


@read.get("/trackers/{slug}/upload")
async def get_upload_template(slug: str, deps: DepsDep) -> dict[str, Any]:
    await deps.store.get_tracker(slug)
    return (await deps.store.upload_template(slug)).model_dump()


class UploadTemplateBody(Body):
    enabled: bool = True
    title_format: str = ""
    description: str = ""
    source_flag: str = ""
    set_private: bool = True
    announce_url: str = ""
    min_description: int = 0
    default_category: int = 0
    upload_url: str = ""
    rules: str = ""


@write.put("/trackers/{slug}/upload")
async def set_upload_template(slug: str, body: UploadTemplateBody, deps: DepsDep) -> dict[str, Any]:
    await deps.store.get_tracker(slug)
    template = UploadTemplate(tracker=slug, **body.model_dump())
    try:
        tm_upload.validate(template)
    except tm_upload.TemplateInvalid as err:
        # Reported here so it shows up in the editor rather than at upload
        # time, when the operator is mid-submission.
        raise ValidationError(str(err)) from err
    await deps.store.set_upload_template(template)
    return (await deps.store.upload_template(slug)).model_dump()


@write.delete("/trackers/{slug}/upload/announce")
async def clear_upload_announce(slug: str, deps: DepsDep) -> dict[str, bool]:
    await deps.store.clear_upload_announce(slug)
    return {"ok": True}
