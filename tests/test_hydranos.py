"""Hydranos instances: its qBittorrent shim, smoothed over."""

from __future__ import annotations

import asyncio
from typing import Any

import httpx
import pytest

from tests.fake_hydranos import FakeHydranos
from tm.config import Config
from tm.models import KIND_HYDRANOS, Instance
from tm.poller import Poller
from tm.qbit import Client, HydranosClient, Pool, QbitError, config_for
from tm.qbit import Config as QbitConfig
from tm.sse import Hub
from tm.store import Filter, Store


def torrent(name: str, category: str, **extra: Any) -> dict[str, Any]:
    return {"name": name, "size": 100, "state": "uploading", "category": category, **extra}


@pytest.fixture
def fake() -> FakeHydranos:
    fake = FakeHydranos()
    fake.torrents = {
        "aaaa": torrent("Loose.Release", "hoard", uploaded=5),
        "bbbb": torrent("A.Film", "films"),
        "cccc": torrent("A.Show", "tv"),
        "dddd": torrent("New.Race", "race"),
    }
    return fake


@pytest.fixture
async def hydranos(fake: FakeHydranos):
    hydranos = HydranosClient(
        QbitConfig(
            base_url="http://hy.test:8199", username="admin", password="pw", kind="hydranos"
        ),
        transport=fake.transport(),
    )
    yield hydranos
    await hydranos.aclose()


# ── Sync ─────────────────────────────────────────────────────────────────


async def test_the_first_sync_is_full_and_then_only_what_moved(
    hydranos: HydranosClient, fake: FakeHydranos
) -> None:
    first = await hydranos.sync_main_data(0)
    assert first.full_update and set(first.torrents) == {"aaaa", "bbbb", "cccc", "dddd"}

    quiet = await hydranos.sync_main_data(first.rid)
    assert not quiet.full_update
    assert quiet.torrents == {} and quiet.torrents_removed == []

    fake.torrents["aaaa"]["uploaded"] = 50
    del fake.torrents["cccc"]
    fake.torrents["eeee"] = torrent("Fresh", "")
    moved = await hydranos.sync_main_data(quiet.rid)
    assert not moved.full_update
    assert moved.torrents["aaaa"] == {"uploaded": 50}
    assert moved.torrents["eeee"]["name"] == "Fresh"
    assert moved.torrents_removed == ["cccc"]


async def test_a_stale_rid_gets_everything_again(hydranos: HydranosClient) -> None:
    """After a failure the poller resets its view and asks with rid 0: it
    must get the whole list, not a delta against what it forgot."""
    first = await hydranos.sync_main_data(0)
    await hydranos.sync_main_data(first.rid)
    again = await hydranos.sync_main_data(0)
    assert again.full_update and len(again.torrents) == 4


async def test_engines_are_their_own_field_and_not_a_category(hydranos: HydranosClient) -> None:
    data = await hydranos.sync_main_data(0)
    by_name = {t["name"]: t for t in data.torrents.values()}
    # Uncategorised: the shim says its engine; tm says no category.
    assert by_name["Loose.Release"]["category"] == ""
    assert by_name["Loose.Release"]["engine"] == "hoard"
    assert by_name["New.Race"]["category"] == ""
    assert by_name["New.Race"]["engine"] == "race"
    # Categorised: its category's mode.
    assert (by_name["A.Film"]["category"], by_name["A.Film"]["engine"]) == ("films", "hoard")
    assert (by_name["A.Show"]["category"], by_name["A.Show"]["engine"]) == ("tv", "race")
    assert set(data.categories) == {"films", "tv"}


async def test_engines_survive_the_native_api_failing(
    hydranos: HydranosClient, fake: FakeHydranos
) -> None:
    fake.modes = {}
    original = fake.handle

    def refuse_native(request: httpx.Request) -> httpx.Response:
        if request.url.path in ("/api/engines", "/api/categories"):
            return httpx.Response(500, json={"error": "boom"})
        return original(request)

    fake.handle = refuse_native  # type: ignore[method-assign]
    other = HydranosClient(hydranos.cfg, transport=httpx.MockTransport(refuse_native))
    try:
        data = await other.sync_main_data(0)
    finally:
        await other.aclose()
    assert data.torrents["aaaa"]["engine"] == "hoard"
    assert data.torrents["bbbb"]["category"] == "films"


# ── What the shim lacks ──────────────────────────────────────────────────


async def test_a_renamed_file_goes_through_the_native_api(
    hydranos: HydranosClient, fake: FakeHydranos
) -> None:
    await hydranos.rename_file("bbbb", "Release.Name/Sub/a.mkv", "Held.Name/Sub/b.mkv")
    await hydranos.rename_file("bbbb", "Release.Name/c.nfo", "Release.Name/d.nfo")
    await hydranos.rename_file("cccc", "single.mkv", "held.mkv")
    assert fake.renames == [
        (
            "bbbb",
            {
                "from": "Sub/a.mkv",
                "to": "Sub/b.mkv",
                "from_folder": "Release.Name",
                "folder": "Held.Name",
            },
        ),
        ("bbbb", {"from": "c.nfo", "to": "d.nfo", "from_folder": "Release.Name"}),
        ("cccc", {"from": "single.mkv", "to": "held.mkv"}),
    ]
    assert not fake.calls_to("torrents/renameFile")


async def test_automatic_management_is_refused_plainly(hydranos: HydranosClient) -> None:
    with pytest.raises(QbitError, match="no automatic torrent management"):
        await hydranos.set_auto_management(["aaaa"], True)


async def test_it_says_it_is_hydranos_and_speaks_the_older_names(
    hydranos: HydranosClient, fake: FakeHydranos
) -> None:
    await hydranos.login()
    assert hydranos.versions == ("2.9.3", "Hydranos 4.4.0")
    await hydranos.stop(["aaaa"])
    assert fake.calls_to("torrents/pause")


async def test_a_lapsed_session_logs_in_again_for_the_native_api(
    hydranos: HydranosClient, fake: FakeHydranos
) -> None:
    await hydranos.login()
    hydranos._http.cookies.clear()
    await hydranos.rename_file("cccc", "a.mkv", "b.mkv")
    assert fake.logins == 2 and len(fake.renames) == 1


# ── Wiring ───────────────────────────────────────────────────────────────


async def test_the_pool_builds_the_client_of_the_instance_kind() -> None:
    pool = Pool(transport=httpx.MockTransport(lambda r: httpx.Response(404)))
    try:
        hydranos = Instance(id=1, name="hy", base_url="http://hy.test", kind=KIND_HYDRANOS)
        plain = Instance(id=2, name="qb", base_url="http://qb.test")
        assert type(await pool.get(1, config_for(hydranos, 5))) is HydranosClient
        assert type(await pool.get(2, config_for(plain, 5))) is Client
    finally:
        await pool.aclose()


async def test_a_polled_hydranos_instance_is_mirrored_with_its_engines(
    store: Store, fake: FakeHydranos
) -> None:
    await store.create_instance(
        Instance(name="hy", kind=KIND_HYDRANOS, base_url="http://hy.test:8199", password="pw")
    )
    pool = Pool(transport=fake.transport())
    poller = Poller(store, Hub(), pool, Config().poll)
    try:
        await poller._reconcile()
        worker, task = next(iter(poller._workers.values()))
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        await worker.poll()
        await worker.poll()
    finally:
        await pool.aclose()

    hoard = await store.query_torrents(Filter(engines=["hoard"]))
    assert sorted(t.name for t in hoard.items) == ["A.Film", "Loose.Release"]
    loose = next(t for t in hoard.items if t.name == "Loose.Release")
    assert loose.category == "" and loose.engine == "hoard"


async def test_the_api_keeps_the_kind(client: httpx.AsyncClient) -> None:
    created = await client.post(
        "/api/v1/instances",
        json={"name": "hy", "kind": "hydranos", "base_url": "http://hy.test:8199"},
    )
    assert created.status_code == 201, created.text
    listed = (await client.get("/api/v1/instances")).json()["items"]
    assert listed[0]["kind"] == "hydranos"

    refused = await client.post(
        "/api/v1/instances", json={"name": "x", "kind": "transmission", "base_url": "http://x"}
    )
    assert refused.status_code == 422
