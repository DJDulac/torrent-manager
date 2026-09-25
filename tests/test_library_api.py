"""The library over HTTP: shapes, status codes, and the error envelope."""

from __future__ import annotations

import httpx
import pytest

from tests.conftest import PASSWORD
from tests.fake_qbit import FakeQbit
from tm import auth as tm_auth
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.config import Config
from tm.qbit import Pool
from tm.sse import Hub
from tm.store import Store


async def category(client: httpx.AsyncClient, path: str) -> dict:
    for top in (await client.get("/api/v1/library/categories")).json()["items"]:
        if top["path"] == path:
            return top
        for child in top["children"]:
            if child["path"] == path:
                return child
    raise AssertionError(f"no category {path}")


async def test_the_tree(client: httpx.AsyncClient) -> None:
    tree = (await client.get("/api/v1/library/categories")).json()["items"]
    assert len(tree) == 7
    video = next(t for t in tree if t["slug"] == "video")
    assert video["parent"] == 0 and video["kind"] == ""
    movies = next(c for c in video["children"] if c["slug"] == "movies")
    # Every list is present even when empty: the admin iterates them.
    for key in ("qbit", "children"):
        assert movies[key] == []
    assert movies["path"] == "video/movies"


async def test_create_edit_delete(client: httpx.AsyncClient) -> None:
    video = await category(client, "video")
    created = await client.post(
        "/api/v1/library/categories",
        json={"name": "Animes", "parent": video["id"], "kind": "series"},
    )
    assert created.status_code == 201
    anime = created.json()
    assert anime["path"] == "video/animes"

    renamed = await client.put(f"/api/v1/library/categories/{anime['id']}", json={"name": "Anime"})
    assert renamed.json()["name"] == "Anime"
    assert renamed.json()["kind"] == "series", "an omitted field is left alone"

    assert (await client.delete(f"/api/v1/library/categories/{anime['id']}")).status_code == 200
    assert (await client.get("/api/v1/library/categories")).status_code == 200


async def test_content_on_a_top_level_category_is_a_422(client: httpx.AsyncClient) -> None:
    video = await category(client, "video")
    response = await client.put(
        f"/api/v1/library/categories/{video['id']}/qbit", json={"primary": "video"}
    )
    assert response.status_code == 422
    assert response.json()["error"]["code"] == "validation"
    assert "top-level" in response.json()["error"]["message"]


async def test_a_duplicate_slug_is_a_409(client: httpx.AsyncClient) -> None:
    video = await category(client, "video")
    response = await client.post(
        "/api/v1/library/categories",
        json={"name": "Movies", "parent": video["id"], "kind": "movie"},
    )
    assert response.status_code == 409
    assert response.json()["error"]["code"] == "duplicate"


async def test_deleting_a_subcategory_with_works_needs_move_to(
    client: httpx.AsyncClient, store: Store
) -> None:
    movies = await category(client, "video/movies")
    await store.execute(
        "INSERT INTO works (subcategory_id, kind, work_key, title) VALUES (?, 'movie', 'k', 'K')",
        (movies["id"],),
    )
    refused = await client.delete(f"/api/v1/library/categories/{movies['id']}")
    assert refused.status_code == 422
    assert "unsorted" in refused.json()["error"]["message"]

    moved = await client.delete(f"/api/v1/library/categories/{movies['id']}?move_to=unsorted")
    assert moved.status_code == 200


async def test_qbit_mapping_round_trip(client: httpx.AsyncClient, seeded) -> None:
    movies = await category(client, "video/movies")
    saved = await client.put(
        f"/api/v1/library/categories/{movies['id']}/qbit",
        json={"primary": "films", "aliases": ["films.cross"]},
    )
    assert saved.status_code == 200
    assert saved.json()["qbit"] == [
        {"name": "films", "primary": True},
        {"name": "films.cross", "primary": False},
    ]

    in_use = {
        q["name"]: q for q in (await client.get("/api/v1/library/qbit-categories")).json()["items"]
    }
    assert in_use["films"]["path"] == "video/movies"
    assert in_use["music"]["subcategory"] == 0


async def test_a_name_mapped_elsewhere_is_a_409_naming_the_owner(
    client: httpx.AsyncClient,
) -> None:
    movies = await category(client, "video/movies")
    series = await category(client, "video/series")
    await client.put(f"/api/v1/library/categories/{movies['id']}/qbit", json={"primary": "films"})
    response = await client.put(
        f"/api/v1/library/categories/{series['id']}/qbit", json={"primary": "films"}
    )
    assert response.status_code == 409
    assert "video/movies" in response.json()["error"]["message"]


async def test_a_tracker_answers_per_subcategory(client: httpx.AsyncClient, seeded) -> None:
    movies = await category(client, "video/movies")
    series = await category(client, "video/series")
    saved = await client.put(
        "/api/v1/trackers/hd/subcategories",
        json={"states": {str(movies["id"]): "allowed", str(series["id"]): "ignored"}},
    )
    assert saved.status_code == 200, saved.text
    listed = (await client.get("/api/v1/trackers/hd/subcategories")).json()["items"]
    assert saved.json()["items"] == listed
    by_path = {s["path"]: s for s in listed}
    assert by_path["video/movies"]["state"] == "allowed"
    assert by_path["video/series"]["state"] == "ignored"
    assert by_path["video/movies"]["category"] == "Video"
    assert {s["state"] for p, s in by_path.items() if not p.startswith("video/")} == {"unset"}

    tracker = (await client.get("/api/v1/trackers/hd")).json()
    assert (tracker["allowed_subcategories"], tracker["ignored_subcategories"]) == (1, 1)

    await client.put(
        "/api/v1/trackers/hd/subcategories", json={"states": {str(movies["id"]): "unset"}}
    )
    listed = (await client.get("/api/v1/trackers/hd/subcategories")).json()["items"]
    assert {s["path"]: s["state"] for s in listed}["video/movies"] == "unset"


async def test_a_tracker_refuses_a_bad_answer(client: httpx.AsyncClient, seeded) -> None:
    video = await category(client, "video")
    movies = await category(client, "video/movies")
    top = await client.put(
        "/api/v1/trackers/hd/subcategories", json={"states": {str(video["id"]): "allowed"}}
    )
    assert top.status_code == 422 and "top-level" in top.json()["error"]["message"]
    unknown = await client.put(
        "/api/v1/trackers/hd/subcategories", json={"states": {str(movies["id"]): "maybe"}}
    )
    assert unknown.status_code == 422
    missing = await client.get("/api/v1/trackers/nope/subcategories")
    assert missing.status_code == 404


async def test_a_host_is_removed_from_its_own_tracker_only(
    client: httpx.AsyncClient, store: Store, seeded
) -> None:
    await store.add_tracker_host(seeded["hd"], "tracker.hd.example")
    other = await client.delete("/api/v1/trackers/flac/hosts/tracker.hd.example")
    assert other.status_code == 404
    assert "tracker.hd.example" in (await client.get("/api/v1/trackers/hd")).json()["hosts"]
    gone = await client.delete("/api/v1/trackers/hd/hosts/TRACKER.hd.example")
    assert gone.status_code == 200
    assert "tracker.hd.example" not in (await client.get("/api/v1/trackers/hd")).json().get(
        "hosts", []
    )


async def test_unattributed_is_not_taken_for_a_tracker_slug(client: httpx.AsyncClient) -> None:
    body = (await client.get("/api/v1/trackers/unattributed")).json()
    assert "items" in body


async def test_writes_need_the_csrf_header(client: httpx.AsyncClient) -> None:
    response = await client.post(
        "/api/v1/library/categories", json={"name": "X"}, headers={"X-CSRF-Token": ""}
    )
    assert response.status_code == 403


# ── Unsorted, filing, and writing categories back ────────────────────────


async def test_unsorted_lists_held_releases(client: httpx.AsyncClient, seeded) -> None:
    await client.post("/api/v1/library/sync")
    page = (await client.get("/api/v1/library/unsorted?qbit=films")).json()
    assert page["total"] == 2
    assert "next_cursor" not in page, "omitted on the last page"
    first = page["items"][0]
    for field in ("id", "name", "size", "file_count", "held", "qbit_mismatch", "work"):
        assert field in first
    assert first["held"][0]["category"] == "films"


async def test_assign_by_filter_then_unsort(client: httpx.AsyncClient, seeded) -> None:
    await client.post("/api/v1/library/sync")
    movies = await category(client, "video/movies")
    filed = await client.post(
        "/api/v1/library/releases/assign",
        json={"filter": {"qbit": "films"}, "subcategory": movies["id"], "write_back": False},
    )
    assert filed.json()["assigned"] == 2
    assert filed.json()["write_back"] is None
    assert (await category(client, "video/movies"))["works"] == 2

    ids = [r["id"] for r in (await client.get("/api/v1/library/unsorted")).json()["items"]]
    assert len(ids) == 2, "two left unsorted"


async def test_assign_to_a_top_level_category_is_a_422(client: httpx.AsyncClient, seeded) -> None:
    await client.post("/api/v1/library/sync")
    video = await category(client, "video")
    ids = [r["id"] for r in (await client.get("/api/v1/library/unsorted")).json()["items"]]
    response = await client.post(
        "/api/v1/library/releases/assign", json={"releases": ids, "subcategory": video["id"]}
    )
    assert response.status_code == 422


@pytest.fixture
async def with_fake_qbit(store: Store):
    """The app wired to a fake qBittorrent, so a write-back runs through the
    real dispatcher and lands on something that answers like an instance."""
    fake = FakeQbit()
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
        actions=Dispatcher(store, pool, hub, cfg.actions, cfg.poll),
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        yield c, fake
    await pool.aclose()


async def test_filing_writes_the_primary_name_back(with_fake_qbit, seeded) -> None:
    """aaaa1111 sits on both instances as 'films'; Movies' primary is
    video-films, which neither instance has yet."""
    client, fake = with_fake_qbit
    movies = await category(client, "video/movies")
    await client.put(
        f"/api/v1/library/categories/{movies['id']}/qbit", json={"primary": "video-films"}
    )
    await client.post("/api/v1/library/sync")
    [big] = (await client.get("/api/v1/library/unsorted?q=Big")).json()["items"]

    body = (
        await client.post(
            "/api/v1/library/releases/assign",
            json={"releases": [big["id"]], "subcategory": movies["id"]},
        )
    ).json()

    assert body["mismatched"] == 2, "one torrent, two instances"
    assert body["write_back"]["failed"] == []
    assert {r["instance"] for r in body["write_back"]["ok"]} == {seeded["a"].id, seeded["b"].id}
    assert "video-films" in fake.categories, "created where it was missing"
    assert len(fake.calls_to("/setCategory")) == 2


async def test_apply_mapping_fixes_existing_mismatches(with_fake_qbit, seeded) -> None:
    client, _ = with_fake_qbit
    movies = await category(client, "video/movies")
    await client.post("/api/v1/library/sync")
    await client.post(
        "/api/v1/library/releases/assign",
        json={"filter": {"qbit": "films"}, "subcategory": movies["id"]},
    )
    # Mapped only now: the filing above had nothing to write back.
    await client.put(
        f"/api/v1/library/categories/{movies['id']}/qbit", json={"primary": "video-films"}
    )
    pending = (await client.get("/api/v1/library/qbit/mismatches")).json()["items"]
    assert {p["target"] for p in pending} == {"video-films"}

    applied = (await client.post("/api/v1/library/qbit/apply", json={})).json()
    assert applied["write_back"]["torrents"] == len(pending)
    assert applied["write_back"]["failed"] == []


async def test_write_back_leaves_auto_managed_torrents_alone(with_fake_qbit, seeded) -> None:
    """Under automatic management a category change moves the files, and a
    cross-seed would take its data out from under the others sharing it."""
    client, fake = with_fake_qbit
    fake.torrents["aaaa1111"] = {"auto_tmm": True}
    movies = await category(client, "video/movies")
    await client.put(
        f"/api/v1/library/categories/{movies['id']}/qbit", json={"primary": "video-films"}
    )
    await client.post("/api/v1/library/sync")
    [big] = (await client.get("/api/v1/library/unsorted?q=Big")).json()["items"]

    body = (
        await client.post(
            "/api/v1/library/releases/assign",
            json={"releases": [big["id"]], "subcategory": movies["id"]},
        )
    ).json()

    assert body["write_back"]["failed"] == []
    assert [(r["count"], r["skipped"]) for r in body["write_back"]["ok"]] == [(0, 1), (0, 1)]
    assert fake.calls_to("/setCategory") == [], "nothing sent for a torrent that would move"
    assert fake.calls_to("/createCategory") == [], "nor a category made for nothing"
