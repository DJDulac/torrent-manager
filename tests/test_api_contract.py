"""The response shapes the unchanged frontend actually reads.

The frontend was carried over from the Go build untouched, which makes it
the specification: every `data.foo.bar` it dereferences is a field the API
has to provide. Nothing else checks that — a missing key is not a type
error in either language, and the symptom is a TypeError in the browser
long after the handler returned 200.

These tests read the field names *out of the frontend source* rather than
restating them, so a new dereference is covered the moment it is written.
"""

from __future__ import annotations

import re
from datetime import datetime
from pathlib import Path
from typing import Any

import httpx
import pytest

from tm import auth as tm_auth
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.config import Config
from tm.content import Scanner
from tm.indexer import Service as IndexerService
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Store
from tm.upload import Service as UploadService

WEB = Path(__file__).resolve().parent.parent / "tm" / "web" / "js"
PASSWORD = "hunter2hunter2"


@pytest.fixture
async def client(store: Store):
    cfg = Config()
    cfg.security.cookie_secure = False
    cfg.metrics.enabled = False
    manager = tm_auth.Manager(store, cfg.security)
    await manager.set_password("admin", PASSWORD)
    hub, pool = Hub(start_revision=store.revision), Pool()
    deps = Deps(
        store=store,
        auth=manager,
        hub=hub,
        clients=pool,
        config=cfg,
        version="test",
        started=datetime.now(),
        actions=Dispatcher(store, pool, hub, cfg.actions, cfg.poll),
        indexer=IndexerService(store),
        content=Scanner(store, hub, pool, cfg.content, 5.0),
        upload=UploadService(store, pool, 5.0, "test"),
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        yield c


def dereferences(module: str, root: str = "data") -> set[str]:
    """Every `root.a.b` path the module dereferences, as dotted strings.

    Only paths of depth two or more matter: a bare `data.foo` that is
    missing yields `undefined`, which the frontend guards with `|| {}` in
    most places, but `data.foo.bar` on a missing `foo` throws.
    """
    source = (WEB / module).read_text()
    found = set()
    for match in re.finditer(rf"\b{root}\.(\w+)\.(\w+)", source):
        found.add(f"{match.group(1)}.{match.group(2)}")
    return found


def resolve(payload: Any, path: str) -> tuple[bool, Any]:
    current = payload
    for part in path.split("."):
        if not isinstance(current, dict) or part not in current:
            return False, None
        current = current[part]
    return True, current


# ── Overview ─────────────────────────────────────────────────────────────


async def test_overview_provides_every_field_the_dashboard_reads(
    client: httpx.AsyncClient, seeded
) -> None:
    """A missing key here is a TypeError in the browser and a 200 in the
    log, which is the worst possible combination to debug."""
    response = await client.get("/api/v1/overview")
    assert response.status_code == 200
    payload = response.json()

    missing = [p for p in sorted(dereferences("overview.js")) if not resolve(payload, p)[0]]
    assert not missing, f"/overview is missing: {missing}"


@pytest.mark.parametrize("range_key", ["24h", "7d", "30d"])
async def test_overview_accepts_every_range_the_ui_offers(
    client: httpx.AsyncClient, range_key: str
) -> None:
    response = await client.get(f"/api/v1/overview?range={range_key}")
    assert response.status_code == 200
    assert response.json()["range"] == range_key


def test_the_ranges_match_the_frontends_own_list() -> None:
    """RANGES is declared in both places; a range the UI offers and the API
    rejects is a button that returns an error."""
    from tm.api.features import RANGES

    source = (WEB / "overview.js").read_text()
    block = re.search(r"const RANGES = \[(.*?)\n\];", source, re.S)
    assert block, "RANGES not found in overview.js"
    frontend = set(re.findall(r"key:\s*'([^']+)'", block.group(1)))
    assert frontend == set(RANGES), f"UI offers {frontend}, API accepts {set(RANGES)}"


async def test_an_unknown_range_is_rejected_not_silently_defaulted(
    client: httpx.AsyncClient,
) -> None:
    response = await client.get("/api/v1/overview?range=decade")
    assert response.status_code == 422


async def test_the_series_is_cumulative_and_client_differenceable(
    client: httpx.AsyncClient, store: Store, seeded
) -> None:
    """The client differences consecutive points for per-hour throughput, so
    the points have to carry `t` and `uploaded` and be ordered."""
    await store.write_rollups()
    payload = (await client.get("/api/v1/overview")).json()
    for point in payload["series"]:
        assert "t" in point
        assert "uploaded" in point
    times = [p["t"] for p in payload["series"]]
    assert times == sorted(times)


async def test_poll_health_reports_never_polled_as_minus_one(
    client: httpx.AsyncClient, seeded
) -> None:
    """The dashboard distinguishes "stale" from "never ran at all"."""
    payload = (await client.get("/api/v1/overview")).json()
    assert payload["poll"]["stalest_success_age_seconds"] == -1
    assert payload["poll"]["instances_enabled"] == 2


async def test_prowlarr_is_reported_as_unconfigured_not_absent(
    client: httpx.AsyncClient,
) -> None:
    """`prowlarrSummary` reads `p.configured` unconditionally."""
    payload = (await client.get("/api/v1/overview")).json()
    assert payload["prowlarr"]["configured"] is False
    assert "indexers" in payload["prowlarr"]


# ── Settings ─────────────────────────────────────────────────────────────


def settings_reads(function: str, variable: str) -> set[str]:
    """The fields one settings.js render function reads off its argument."""
    source = (WEB / "settings.js").read_text()
    body = re.search(rf"function {function}\([^)]*\)\s*\{{(.*?)\n\}}", source, re.S)
    assert body, f"{function} not found in settings.js"
    return set(re.findall(rf"{variable}\.(\w+)", body.group(1)))


async def test_prowlarr_unconfigured_still_answers_what_settings_reads(
    client: httpx.AsyncClient,
) -> None:
    payload = (await client.get("/api/v1/prowlarr")).json()
    # The page branches on `configured` before touching anything else.
    assert payload["configured"] is False


async def test_a_configured_prowlarr_says_so(client: httpx.AsyncClient, store: Store) -> None:
    """Without `configured`, the settings page reads undefined and reports a
    working server as not set up."""
    from tm.store import ProwlarrConfig

    await store.set_prowlarr(ProwlarrConfig(base_url="http://p.test", api_key="k"))
    payload = (await client.get("/api/v1/prowlarr")).json()
    assert payload["configured"] is True

    missing = [f for f in sorted(settings_reads("renderProwlarr", "cfg")) if f not in payload]
    assert not missing, f"/prowlarr is missing: {missing}"


async def test_the_prowlarr_api_key_never_reaches_the_browser(
    client: httpx.AsyncClient, store: Store
) -> None:
    from tm.store import ProwlarrConfig

    await store.set_prowlarr(ProwlarrConfig(base_url="http://p.test", api_key="SECRETKEY"))
    assert "SECRETKEY" not in (await client.get("/api/v1/prowlarr")).text


# ── The other views ──────────────────────────────────────────────────────


async def test_stats_provides_what_the_header_reads(client: httpx.AsyncClient, seeded) -> None:
    payload = (await client.get("/api/v1/stats")).json()
    for key in ("torrents", "instances", "trackers"):
        assert key in payload


async def test_content_scan_provides_what_the_banner_reads(
    client: httpx.AsyncClient,
) -> None:
    payload = (await client.get("/api/v1/content/scan")).json()
    missing = [p for p in sorted(dereferences("content.js", "scan")) if not resolve(payload, p)[0]]
    assert not missing, f"/content/scan is missing: {missing}"
    for key in ("paused", "pending", "scanned", "groups"):
        assert key in payload


async def test_torrent_list_envelope(client: httpx.AsyncClient, seeded) -> None:
    payload = (await client.get("/api/v1/torrents")).json()
    for key in ("items", "total", "next_cursor", "revision"):
        assert key in payload


async def test_content_groups_envelope(client: httpx.AsyncClient) -> None:
    payload = (await client.get("/api/v1/content/groups")).json()
    for key in ("items", "total", "next_cursor", "revision"):
        assert key in payload
