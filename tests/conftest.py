"""Shared fixtures."""

from __future__ import annotations

from datetime import datetime

import httpx
import pytest
import structlog

from tm import auth as tm_auth
from tm import secret
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.config import Config
from tm.content import Scanner
from tm.indexer import Service as IndexerService
from tm.models import Instance, Torrent, Tracker
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Store
from tm.upload import Service as UploadService

PASSWORD = "hunter2hunter2"


@pytest.fixture(autouse=True)
def _logging_left_as_found():
    """A command run under CliRunner configures logging onto its captured
    stderr — cached, and closed once the command returns. Left in place,
    the next test to log an error writes to a closed file."""
    yield
    structlog.reset_defaults()


@pytest.fixture
async def store(tmp_path):
    """An empty, migrated database with a working encryption key."""
    box = secret.Box(secret.generate_key())
    async with await Store.open(str(tmp_path / "tm.db"), box=box) as st:
        yield st


@pytest.fixture
async def seeded(store: Store):
    """Two instances, two trackers and a handful of torrents.

    Deliberately includes a cross-seed (the same infohash on both
    instances), because that pair is the identity the whole data model is
    built around and most off-by-one bugs show up there first.
    """
    a = await store.create_instance(
        Instance(name="seedbox-nl", base_url="http://a.test", username="u", password="p")
    )
    b = await store.create_instance(
        Instance(name="home", base_url="http://b.test", username="u", password="p")
    )

    hd = await store.upsert_tracker(Tracker(slug="hd", name="Example HD"))
    flac = await store.upsert_tracker(Tracker(slug="flac", name="Example FLAC"))
    await store.add_tracker_host(hd, "tracker.hd.example")
    await store.add_tracker_host(flac, "tracker.flac.example")

    await store.upsert_torrents(
        a.id,
        [
            Torrent(
                hash="aaaa1111",
                name="Big.Movie.2024.1080p",
                size=8_000_000_000,
                state="uploading",
                ratio=2.5,
                uploaded=20_000_000_000,
                added_on=1700000000,
                category="films",
                tags=["keep", "hd"],
                save_path="/data/films",
                seeding_time=400000,
            ),
            Torrent(
                hash="bbbb2222",
                name="Some.Album.FLAC",
                size=400_000_000,
                state="stalledUP",
                ratio=0.4,
                uploaded=160_000_000,
                added_on=1700001000,
                category="music",
                tags=["keep"],
                save_path="/data/music",
            ),
            Torrent(
                hash="cccc3333",
                name="Another.Movie.2023.2160p",
                size=30_000_000_000,
                state="pausedUP",
                ratio=0.0,
                added_on=1700002000,
                category="films",
                save_path="/data/films",
            ),
        ],
    )
    # aaaa1111 also lives on the second instance: a cross-seed, not a duplicate.
    await store.upsert_torrents(
        b.id,
        [
            Torrent(
                hash="aaaa1111",
                name="Big.Movie.2024.1080p",
                size=8_000_000_000,
                state="uploading",
                ratio=1.1,
                added_on=1700003000,
                category="films",
                save_path="/mnt/films",
            ),
            Torrent(
                hash="dddd4444",
                name="Documentary.Series.S01",
                size=12_000_000_000,
                state="downloading",
                ratio=0.0,
                added_on=1700004000,
                category="tv",
                save_path="/mnt/tv",
            ),
        ],
    )
    return {"a": a, "b": b, "hd": hd, "flac": flac}


@pytest.fixture
async def client(store: Store):
    """A signed-in API client over the real app, with CSRF set up.

    A module that defines its own ``client`` (test_api.py, which tests
    signing in) overrides this one.
    """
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
