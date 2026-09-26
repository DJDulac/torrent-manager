"""Downloading a torrent from a UNIT3D site by its id, with the account,
and adding it to an instance."""

from __future__ import annotations

import json
from datetime import datetime

import httpx
import pytest

from tests.conftest import PASSWORD
from tests.fake_qbit import FakeQbit
from tests.fake_sites import DOWNLOADS, RULES_FIRST, FakeUnit3d, make_torrent
from tm import auth as tm_auth
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.config import Config
from tm.models import Instance, Torrent, Tracker
from tm.qbit import Pool
from tm.sites import SiteError
from tm.sites.unit3d import torrent_id
from tm.sites.worker import SiteStats
from tm.sse import Hub
from tm.store import NotFoundError, Store
from tm.torrentfile.meta import parse_meta

MOVIE = DOWNLOADS[123]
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


# ── Over HTTP ────────────────────────────────────────────────────────────


@pytest.fixture
def site() -> FakeUnit3d:
    return FakeUnit3d()


@pytest.fixture
async def api(store: Store, seeded, fake: FakeQbit, site: FakeUnit3d):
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
        sites=SiteStats(store, hub, transport=site.transport(), login_delay=0.25),
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        yield c
    await pool.aclose()


# ── Downloading from a UNIT3D site ───────────────────────────────────────


@pytest.fixture
async def unit3d(store: Store) -> int:
    tracker = await store.upsert_tracker(
        Tracker(slug="u3", name="U3", site_url="https://unit3d.test")
    )
    await store.set_tracker_account(
        tracker,
        engine="unit3d",
        base_url="https://unit3d.test",
        auth="password",
        username="me",
        secret_value="pw",
    )
    return tracker


@pytest.mark.parametrize(
    ("text", "number"),
    [
        ("123", 123),
        (" https://unit3d.test/torrents/123 ", 123),
        ("https://unit3d.test/torrents/123?tab=files#x", 123),
        ("https://unit3d.test/torrents/download/77", 77),
    ],
)
def test_a_torrents_id(text: str, number: int) -> None:
    assert torrent_id(text) == number


def test_what_is_not_an_id() -> None:
    with pytest.raises(SiteError, match="not a torrent id"):
        torrent_id("https://unit3d.test/users/me")


async def test_a_torrent_is_fetched_with_the_account(
    store: Store, unit3d: int, site: FakeUnit3d
) -> None:
    sites = SiteStats(store, transport=site.transport(), login_delay=0.25)
    fetched = await sites.fetch_torrent(unit3d, "https://unit3d.test/torrents/123")
    assert (fetched.torrent_id, fetched.name, fetched.infohash) == (
        123,
        "Some.Movie.2024.1080p",
        MOVIE_HASH,
    )
    assert fetched.private and fetched.files == 1 and fetched.size == 1000
    assert "PASSKEY123" not in json.dumps(fetched.as_json()), "the file stays on the server"

    await sites.fetch_torrent(unit3d, "124")
    assert site.logins == 1 and site.downloads == [123, 124], "one login, kept"

    taken = sites.take(fetched.token, unit3d)
    assert taken.data == MOVIE
    with pytest.raises(NotFoundError, match="look the torrent up again"):
        sites.take(fetched.token, unit3d)


async def test_a_look_up_is_the_trackers_own(store: Store, unit3d: int, site: FakeUnit3d) -> None:
    sites = SiteStats(store, transport=site.transport(), login_delay=0.25)
    fetched = await sites.fetch_torrent(unit3d, "123")
    other = await store.upsert_tracker(Tracker(slug="other", name="Other"))
    with pytest.raises(NotFoundError):
        sites.take(fetched.token, other)


@pytest.mark.parametrize(
    ("text", "message"),
    [
        ("999", "the site has no torrent 999"),
        (str(RULES_FIRST), "You must accept the rules before downloading"),
    ],
)
async def test_what_the_site_refuses_is_said(
    store: Store, unit3d: int, site: FakeUnit3d, text: str, message: str
) -> None:
    sites = SiteStats(store, transport=site.transport(), login_delay=0.25)
    with pytest.raises(SiteError, match=message):
        await sites.fetch_torrent(unit3d, text)


async def test_gazelle_cannot_download_yet(store: Store) -> None:
    tracker = await store.upsert_tracker(Tracker(slug="gz", name="GZ"))
    await store.set_tracker_account(
        tracker, engine="gazelle", base_url="https://gz.test", auth="api_key", secret_value="k"
    )
    with pytest.raises(SiteError, match="gazelle sites is not supported yet"):
        await SiteStats(store).fetch_torrent(tracker, "1")


async def test_look_up_then_add_over_http(
    api: httpx.AsyncClient, store: Store, seeded, unit3d: int, fake: FakeQbit
) -> None:
    await store.upsert_torrents(seeded["b"].id, [Torrent(hash=MOVIE_HASH, name="held")])
    found = await api.post("/api/v1/trackers/u3/download/lookup", json={"torrent": "123"})
    assert found.status_code == 200, found.text
    body = found.json()
    assert body["name"] == "Some.Movie.2024.1080p"
    assert body["held"] == [{"instance": seeded["b"].id, "name": seeded["b"].name}]
    assert "PASSKEY123" not in found.text

    added = await api.post(
        "/api/v1/trackers/u3/download",
        json={"token": body["token"], "instance": seeded["a"].id, "category": "films"},
    )
    assert added.status_code == 200, added.text
    assert added.json()["added"][0]["hash"] == MOVIE_HASH
    assert len(added_files(fake)) == 1
    # Unchecked "add it stopped" is said as false: left out, the instance's
    # own "do not start" preference would add it stopped anyway.
    assert b'name="stopped"\r\n\r\nfalse' in added_files(fake)[0].content

    again = await api.post(
        "/api/v1/trackers/u3/download", json={"token": body["token"], "instance": seeded["a"].id}
    )
    assert again.status_code == 404, "a look-up is used up by its Add"

    refused = await api.post("/api/v1/trackers/u3/download/lookup", json={"torrent": "999"})
    assert refused.status_code == 502
    assert "no torrent 999" in refused.json()["error"]["message"]


def test_a_passkeyless_torrent_still_parses() -> None:
    assert parse_meta(make_torrent("x", passkey="")).name == "x"


# ── The command ──────────────────────────────────────────────────────────


def test_the_command(tmp_path, monkeypatch) -> None:
    import asyncio

    from typer.testing import CliRunner

    from tm.cli import _register_subcommands, app
    from tm.cli import tracker as cli_tracker
    from tm.cli.common import open_store
    from tm.config import load

    _register_subcommands()
    runner = CliRunner()
    config = tmp_path / "config.yaml"
    config.write_text(f"database:\n  path: {tmp_path / 'tm.db'}\nlog:\n  level: error\n")

    def tm(*args: str):
        return runner.invoke(app, ["--config", str(config), *args])

    assert tm("migrate").exit_code == 0

    async def setup() -> None:
        async with open_store(load(str(config))) as store:
            await store.create_instance(
                Instance(name="box", base_url="http://qbit.test", username="u", password="p")
            )
            tracker = await store.upsert_tracker(Tracker(slug="u3", name="U3"))
            await store.set_tracker_account(
                tracker,
                engine="unit3d",
                base_url="https://unit3d.test",
                auth="password",
                username="me",
                secret_value="pw",
            )

    asyncio.run(setup())
    site, qbit = FakeUnit3d(), FakeQbit()
    real_sites, real_pool = SiteStats.__init__, Pool.__init__

    def sites_init(self, store, hub=None, *, transport=None, login_delay=None):
        real_sites(self, store, hub, transport=site.transport(), login_delay=0.25)

    def pool_init(self, *args, **kwargs):
        real_pool(self, transport=qbit.transport())

    monkeypatch.setattr(SiteStats, "__init__", sites_init)
    monkeypatch.setattr(cli_tracker.Pool, "__init__", pool_init)

    done = tm(
        "tracker", "download", "u3", "https://unit3d.test/torrents/123", "-i", "box", "-c", "films"
    )
    assert done.exit_code == 0, done.output
    assert "added Some.Movie.2024.1080p to box" in done.stdout
    assert len(added_files(qbit)) == 1

    missing = tm("tracker", "download", "u3", "999", "-i", "box")
    assert missing.exit_code != 0 and "no torrent 999" in missing.stderr
