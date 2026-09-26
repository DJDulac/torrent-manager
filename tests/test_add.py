"""Adding torrents: the one add path — .torrent files and magnets, each
reported as added, already there, or failed — and POST /torrents, which
the Add dialog sends."""

from __future__ import annotations

import base64
import json
from datetime import datetime

import httpx
import pytest

from tests.conftest import PASSWORD
from tests.fake_qbit import FakeQbit
from tm import auth as tm_auth
from tm.action import AddRequest, AddSource, Dispatcher, PathNotAllowed, magnet_infohash
from tm.api import Deps, create_app
from tm.config import Config
from tm.models import Instance, Torrent
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Store
from tm.torrentfile.bencode import encode
from tm.torrentfile.meta import parse_meta


def make_torrent(name: str, *, passkey: str = "PASSKEY123", size: int = 1000) -> bytes:
    """A small single-file private .torrent announcing with a passkey."""
    return encode(
        {
            b"announce": f"https://tracker.test/announce/{passkey}".encode(),
            b"info": {
                b"name": name.encode(),
                b"length": size,
                b"piece length": 16384,
                b"pieces": b"\x01" * 20,
                b"private": 1,
            },
        }
    )


MOVIE = make_torrent("Some.Movie.2024.1080p")
SHOW = make_torrent("Another.Show.S01")
MOVIE_HASH = parse_meta(MOVIE).infohash


@pytest.fixture
def fake() -> FakeQbit:
    return FakeQbit()


@pytest.fixture
async def dispatcher(store: Store, seeded, fake: FakeQbit):
    cfg = Config()
    pool = Pool(transport=fake.transport())
    yield Dispatcher(store, pool, Hub(), cfg.actions, cfg.poll)
    await pool.aclose()


def added_files(fake: FakeQbit) -> list[httpx.Request]:
    return fake.calls_to("torrents/add")


# ── The add path ─────────────────────────────────────────────────────────


async def test_a_torrent_file_is_added_with_its_options(
    dispatcher: Dispatcher, seeded, fake: FakeQbit, store: Store
) -> None:
    result = await dispatcher.add(
        AddRequest(
            instance=seeded["a"].id,
            sources=[AddSource(name="movie.torrent", data=MOVIE)],
            category="films",
            tags=["new"],
            paused=True,
            origin="tracker:site#123",
            actor="ui",
        )
    )
    assert result.added == [{"hash": MOVIE_HASH, "name": "Some.Movie.2024.1080p"}]
    [call] = added_files(fake)
    body = call.content
    assert b'name="category"\r\n\r\nfilms' in body and b"PASSKEY123" in body, (
        "the .torrent goes to qBittorrent as it came, passkey and all"
    )
    [entry] = await store.audit(limit=1)
    assert (entry.action, entry.outcome, entry.actor) == ("add", "ok", "ui")
    assert json.loads(entry.params)["origin"] == "tracker:site#123"
    assert [t.hash for t in entry.targets] == [MOVIE_HASH]


async def test_a_torrent_already_there_is_a_duplicate_not_sent(
    dispatcher: Dispatcher, seeded, fake: FakeQbit, store: Store
) -> None:
    await store.upsert_torrents(seeded["a"].id, [Torrent(hash=MOVIE_HASH, name="held")])
    result = await dispatcher.add(
        AddRequest(instance=seeded["a"].id, sources=[AddSource(name="m", data=MOVIE)])
    )
    assert result.duplicates == [{"hash": MOVIE_HASH, "name": "Some.Movie.2024.1080p"}]
    assert added_files(fake) == [] and result.outcome == "ok"


async def test_each_source_is_reported_on_its_own(
    dispatcher: Dispatcher, seeded, fake: FakeQbit
) -> None:
    b32 = base64.b32encode(bytes.fromhex("ab" * 20)).decode()
    result = await dispatcher.add(
        AddRequest(
            instance=seeded["a"].id,
            sources=[
                AddSource(name="junk.torrent", data=b"not bencode"),
                AddSource(name="hex", magnet=f"magnet:?xt=urn:btih:{'cd' * 20}&dn=x"),
                AddSource(name="b32", magnet=f"magnet:?xt=urn:btih:{b32}"),
                AddSource(name="nohash", magnet="magnet:?dn=nothing"),
            ],
        )
    )
    assert [a["hash"] for a in result.added] == ["cd" * 20, "ab" * 20]
    assert [f["source"] for f in result.failed] == ["junk.torrent", "nohash"]
    assert result.outcome == "partial"


def test_a_magnets_infohash() -> None:
    assert magnet_infohash(f"magnet:?xt=urn:btih:{'AB' * 20}") == "ab" * 20
    assert magnet_infohash("magnet:?xt=urn:btmh:1220abc") == ""


async def test_a_save_path_outside_the_instances_is_refused(
    store: Store, seeded, fake: FakeQbit
) -> None:
    instance = seeded["a"]
    await store.update_instance(
        Instance(
            id=instance.id,
            name=instance.name,
            base_url=instance.base_url,
            username=instance.username,
            allowed_paths=["/mnt/data"],
        )
    )
    cfg = Config()
    pool = Pool(transport=fake.transport())
    try:
        with pytest.raises(PathNotAllowed):
            await Dispatcher(store, pool, Hub(), cfg.actions, cfg.poll).add(
                AddRequest(
                    instance=instance.id,
                    sources=[AddSource(data=MOVIE)],
                    save_path="/etc",
                )
            )
    finally:
        await pool.aclose()
    assert added_files(fake) == []


# ── Over HTTP ────────────────────────────────────────────────────────────


@pytest.fixture
async def api(store: Store, seeded, fake: FakeQbit):
    cfg = Config()
    cfg.security.cookie_secure = False
    cfg.metrics.enabled = False
    manager = tm_auth.Manager(store, cfg.security)
    await manager.set_password("admin", PASSWORD)
    hub, pool = Hub(start_revision=store.revision), Pool(transport=fake.transport())
    deps = Deps(
        store=store,
        auth=manager,
        hub=hub,
        clients=pool,
        config=cfg,
        version="test",
        started=datetime.now(),
        actions=Dispatcher(store, pool, hub, cfg.actions, cfg.poll),
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        yield c
    await pool.aclose()


async def test_the_add_dialogs_upload(api: httpx.AsyncClient, seeded, fake: FakeQbit) -> None:
    """POST /torrents, as the Add dialog sends it: it had gone missing, and
    every add from the UI answered 404."""
    response = await api.post(
        "/api/v1/torrents",
        data={"instance": str(seeded["a"].id), "category": "films", "paused": "true"},
        files=[
            ("file", ("movie.torrent", MOVIE, "application/x-bittorrent")),
            ("file", ("junk.torrent", b"junk", "application/x-bittorrent")),
        ],
    )
    assert response.status_code == 200, response.text
    body = response.json()
    assert [a["name"] for a in body["added"]] == ["Some.Movie.2024.1080p"]
    assert [f["source"] for f in body["failed"]] == ["junk.torrent"]
    assert len(added_files(fake)) == 1
    assert b'name="stopped"\r\n\r\ntrue' in added_files(fake)[0].content

    # Nothing said: the instance's own default decides.
    await api.post(
        "/api/v1/torrents",
        data={"instance": str(seeded["a"].id)},
        files=[("file", ("show.torrent", SHOW, "application/x-bittorrent"))],
    )
    assert b'name="stopped"' not in added_files(fake)[1].content

    missing = await api.post("/api/v1/torrents", data={"instance": str(seeded["a"].id)})
    assert missing.status_code == 422
