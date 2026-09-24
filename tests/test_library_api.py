"""The library over HTTP: shapes, status codes, and the error envelope."""

from __future__ import annotations

import httpx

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
    for key in ("ignores", "qbit", "children"):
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


async def test_ignores_take_tracker_slugs(client: httpx.AsyncClient, seeded) -> None:
    audios = await category(client, "audios")
    saved = await client.put(
        f"/api/v1/library/categories/{audios['id']}/ignores", json={"trackers": ["hd"]}
    )
    assert saved.json()["ignores"] == ["hd"]
    unknown = await client.put(
        f"/api/v1/library/categories/{audios['id']}/ignores", json={"trackers": ["nope"]}
    )
    assert unknown.status_code == 422


async def test_writes_need_the_csrf_header(client: httpx.AsyncClient) -> None:
    response = await client.post(
        "/api/v1/library/categories", json={"name": "X"}, headers={"X-CSRF-Token": ""}
    )
    assert response.status_code == 403
