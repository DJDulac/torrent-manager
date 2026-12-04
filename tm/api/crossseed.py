"""Cross-seed: its settings, runs, and the matches waiting for a decision.
See docs/cross-seed.md."""

from __future__ import annotations

from typing import Annotated, Any

from fastapi import APIRouter, Depends, Query
from pydantic import Field

from tm.api.deps import Deps, deps_of, require_csrf, require_session
from tm.api.errors import NotImplementedYetError, ValidationError
from tm.api.routes import Body, items
from tm.crossseed import ssh as tm_ssh
from tm.crossseed.worker import plan_sources
from tm.models import (
    MATCH_APPROVED,
    MATCH_FAILED,
    MATCH_PENDING,
    MATCH_REJECTED,
    RUN_CANCELLED,
    RUN_PAUSED,
    RUN_RUNNING,
    CrossSeedFilters,
    CrossSeedSettings,
    InstanceSSH,
)

__all__ = ["read", "write"]

DepsDep = Annotated[Deps, Depends(deps_of)]

read = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session)])
write = APIRouter(prefix="/api/v1", dependencies=[Depends(require_session), Depends(require_csrf)])


def _wake(deps: Deps) -> None:
    if deps.crossseed is not None:
        deps.crossseed.trigger()


@read.get("/cross-seed")
async def overview(deps: DepsDep) -> dict[str, Any]:
    """Everything the page opens with: the run going (or the last one), the
    trackers a run can search, and how many matches are in each state."""
    runs = await deps.store.cross_seed_runs(limit=10)
    active = await deps.store.active_cross_seed_run()
    trackers = [
        {"slug": k.slug, "name": k.name}
        for k in sorted(await deps.store.list_trackers(), key=lambda k: k.name.lower())
        if k.prowlarr_id
    ]
    return {
        "active": active.model_dump() if active else None,
        "runs": [r.model_dump() for r in runs],
        "trackers": trackers,
        "counts": await deps.store.cross_seed_counts(),
        "running": deps.crossseed is not None,
        # Instances whose data folders a run can look at.
        "ssh_instances": await deps.store.ssh_instances(),
    }


@read.get("/cross-seed/settings")
async def get_settings(deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.cross_seed_settings()).model_dump()


@write.put("/cross-seed/settings")
async def set_settings(body: CrossSeedSettings, deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.set_cross_seed_settings(body)).model_dump()


class RunBody(Body):
    # Tracker slugs, chosen for this run.
    trackers: list[str]
    instances: list[int] = Field(default_factory=list)
    categories: list[str] = Field(default_factory=list)
    torrents: bool = True
    # The data folders of instances with SSH, too.
    data: bool = False
    # Search again what was searched within the re-search window.
    again: bool = False


@write.post("/cross-seed/runs", status_code=201)
async def start_run(body: RunBody, deps: DepsDep) -> dict[str, Any]:
    if deps.crossseed is None:
        raise NotImplementedYetError("cross-seed runs only in `tm serve` with polling on")
    by_slug = {k.slug: k for k in await deps.store.list_trackers()}
    unknown = [s for s in body.trackers if s not in by_slug or not by_slug[s].prowlarr_id]
    if unknown:
        raise ValidationError(f"not a tracker Prowlarr can search: {', '.join(unknown)}")
    settings = await deps.store.cross_seed_settings()
    if not body.torrents and not body.data:
        raise ValidationError("look at torrents, data folders, or both")
    filters = CrossSeedFilters(
        instances=body.instances, categories=body.categories, torrents=body.torrents, data=body.data
    )
    try:
        sources = await plan_sources(deps.store, filters, settings.min_size_bytes)
    except tm_ssh.SSHError as err:
        raise ValidationError(f"the data folders cannot be read: {err}") from err
    run = await deps.store.create_cross_seed_run(
        [by_slug[s].id for s in dict.fromkeys(body.trackers)], filters, body.again, sources
    )
    _wake(deps)
    return run.model_dump()


@read.get("/cross-seed/runs/{run_id}")
async def get_run(run_id: int, deps: DepsDep) -> dict[str, Any]:
    run = await deps.store.cross_seed_run(run_id)
    return {**run.model_dump(), "sources": await deps.store.run_sources(run_id)}


_MOVES = {
    "pause": ((RUN_RUNNING,), RUN_PAUSED),
    "resume": ((RUN_PAUSED,), RUN_RUNNING),
    "cancel": ((RUN_RUNNING, RUN_PAUSED), RUN_CANCELLED),
}


async def _move(deps: Deps, run_id: int, move: str) -> dict[str, Any]:
    run = await deps.store.cross_seed_run(run_id)
    allowed, to = _MOVES[move]
    if run.state not in allowed:
        raise ValidationError(f"the run is {run.state}: it cannot be {to}")
    await deps.store.set_cross_seed_run_state(run_id, to)
    _wake(deps)
    return (await deps.store.cross_seed_run(run_id)).model_dump()


@write.post("/cross-seed/runs/{run_id}/pause")
async def pause_run(run_id: int, deps: DepsDep) -> dict[str, Any]:
    return await _move(deps, run_id, "pause")


@write.post("/cross-seed/runs/{run_id}/resume")
async def resume_run(run_id: int, deps: DepsDep) -> dict[str, Any]:
    return await _move(deps, run_id, "resume")


@write.post("/cross-seed/runs/{run_id}/cancel")
async def cancel_run(run_id: int, deps: DepsDep) -> dict[str, Any]:
    """Stop it for good; what it found stays."""
    return await _move(deps, run_id, "cancel")


@read.get("/cross-seed/matches")
async def list_matches(
    deps: DepsDep,
    state: Annotated[list[str] | None, Query()] = None,
    run: int = 0,
    limit: int = 200,
) -> dict[str, Any]:
    matches = await deps.store.cross_seed_matches(
        states=state, run_id=run, limit=max(1, min(limit, 1000))
    )
    return items([m.model_dump() for m in matches])


class DecisionBody(Body):
    ids: list[int]


async def _decide(deps: Deps, ids: list[int], to: str, sources: tuple[str, ...]) -> dict[str, Any]:
    if not ids:
        raise ValidationError("choose at least one match")
    changed = [i for i in ids if await deps.store.set_cross_seed_match(i, to, only_from=sources)]
    _wake(deps)
    return {"changed": changed, "unchanged": [i for i in ids if i not in changed]}


@write.post("/cross-seed/matches/approve")
async def approve(body: DecisionBody, deps: DepsDep) -> dict[str, Any]:
    """Add them: a pending match, or a failed or rejected one tried again."""
    return await _decide(
        deps, body.ids, MATCH_APPROVED, (MATCH_PENDING, MATCH_FAILED, MATCH_REJECTED)
    )


@write.post("/cross-seed/matches/reject")
async def reject(body: DecisionBody, deps: DepsDep) -> dict[str, Any]:
    return await _decide(deps, body.ids, MATCH_REJECTED, (MATCH_PENDING, MATCH_FAILED))


# ── SSH to an instance's storage ─────────────────────────────────────────


@read.get("/ssh/key")
async def ssh_key(deps: DepsDep) -> dict[str, str]:
    """tm's public key, for each host's authorized_keys; made the first
    time it is asked for."""
    return {"public_key": await tm_ssh.public_key(deps.store)}


@read.get("/instances/{instance_id}/ssh")
async def get_instance_ssh(instance_id: int, deps: DepsDep) -> dict[str, Any]:
    return (await deps.store.instance_ssh(instance_id)).model_dump()


class InstanceSSHBody(Body):
    host: str = ""
    port: int = 22
    user: str = ""
    mappings: str = ""
    data_roots: str = ""
    link_dir: str = ""


@write.put("/instances/{instance_id}/ssh")
async def set_instance_ssh(
    instance_id: int, body: InstanceSSHBody, deps: DepsDep
) -> dict[str, Any]:
    """Save it; an empty host forgets it. Test it next: that records the
    host's key."""
    saved = await deps.store.set_instance_ssh(instance_id, InstanceSSH(**body.model_dump()))
    return saved.model_dump()


@write.post("/instances/{instance_id}/ssh/test")
async def test_instance_ssh(instance_id: int, deps: DepsDep) -> dict[str, Any]:
    """Connect, recording the host's key the first time, and look at each
    data root and the link folder — that it takes hardlinks."""
    await deps.store.instance_ssh(instance_id)
    return await tm_ssh.check(deps.store, instance_id)
