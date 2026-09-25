"""Categories, subcategories and the qBittorrent mapping."""

from __future__ import annotations

import sqlite3

import pytest

from tm.models import Torrent, Tracker
from tm.store import UNSORTED, DuplicateError, InvalidError, NotFoundError, Store


async def sub(store: Store, path: str) -> int:
    return (await store.resolve_category(path)).id


async def add_work(store: Store, sub_id: int, key: str, *, releases: int = 1) -> int:
    """A work with releases, written past the store the way phase-2 code
    will write it."""
    work = await store.fetch_value(
        """INSERT INTO works (subcategory_id, kind, work_key, title)
           SELECT id, kind, ?, ? FROM categories WHERE id = ? RETURNING id""",
        (key, key.title(), sub_id),
    )
    for i in range(releases):
        await store.execute(
            """INSERT INTO releases (work_id, name, origin, placed_by)
               VALUES (?, ?, 'held', 'manual')""",
            (work, f"{key}.release.{i}"),
        )
    return int(work)


# ── The seed ─────────────────────────────────────────────────────────────


async def test_the_seed_is_categories_txt(store: Store) -> None:
    tree = await store.category_tree()
    assert [t.name for t in tree] == [
        "Applications",
        "Audios",
        "Ebooks",
        "Formations",
        "Video Games",
        "Video",
        "XXX",
    ]
    assert sum(len(t.children) for t in tree) == 36
    video = next(t for t in tree if t.slug == "video")
    assert [c.name for c in video.children] == [
        "Documentaries",
        "TV Shows",
        "Movies",
        "Series",
        "Shows & Concerts",
        "Sports",
        "Videos-Clips",
    ]


async def test_top_level_categories_have_no_kind(store: Store) -> None:
    for top in await store.category_tree():
        assert top.kind == ""
        assert all(child.kind for child in top.children)


async def test_the_video_kinds(store: Store) -> None:
    assert (await store.resolve_category("video/movies")).kind == "movie"
    assert (await store.resolve_category("video/series")).kind == "series"
    assert (await store.resolve_category("audios/musics")).kind == "music"
    # TMDB excludes adult titles, so the movie kind would only fail there.
    assert (await store.resolve_category("xxx/movies")).kind == "generic"


async def test_a_slug_is_unique_among_siblings_only(store: Store) -> None:
    """ "movies" exists under both Video and XXX."""
    assert (await store.resolve_category("video/movies")).id != (
        await store.resolve_category("xxx/movies")
    ).id


async def test_resolve_accepts_an_id_a_slug_or_a_path(store: Store) -> None:
    by_path = await store.resolve_category("video/series")
    assert (await store.resolve_category(str(by_path.id))).path == "video/series"
    assert (await store.resolve_category("video")).parent == 0
    with pytest.raises(NotFoundError):
        await store.resolve_category("video/nope")


# ── Creating ─────────────────────────────────────────────────────────────


async def test_create_a_category_and_a_subcategory(store: Store) -> None:
    top = await store.create_category("Science")
    child = await store.create_category("Physics", parent=top.id, kind="book")
    assert child.path == "science/physics"
    assert child.kind == "book"
    assert (await store.get_category(top.id)).children[0].id == child.id


async def test_a_new_subcategory_goes_last_among_its_siblings(store: Store) -> None:
    video = await store.resolve_category("video")
    added = await store.create_category("Animes", parent=video.id, kind="series")
    assert added.position == len(video.children)


async def test_a_subcategory_defaults_to_the_generic_kind(store: Store) -> None:
    top = await store.create_category("Misc")
    assert (await store.create_category("Stuff", parent=top.id)).kind == "generic"


async def test_a_top_level_category_cannot_have_a_kind(store: Store) -> None:
    with pytest.raises(InvalidError, match="no kind"):
        await store.create_category("Films", kind="movie")


async def test_a_subcategory_cannot_contain_another(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    with pytest.raises(InvalidError, match="cannot contain"):
        await store.create_category("4K", parent=movies.id, kind="movie")


async def test_an_unknown_kind_is_refused(store: Store) -> None:
    video = await store.resolve_category("video")
    with pytest.raises(InvalidError, match="unknown kind"):
        await store.create_category("Clips", parent=video.id, kind="clip")


async def test_a_sibling_slug_collision_is_a_duplicate(store: Store) -> None:
    video = await store.resolve_category("video")
    with pytest.raises(DuplicateError):
        await store.create_category("Movies", parent=video.id, kind="movie")


async def test_a_name_with_no_url_characters_needs_a_slug(store: Store) -> None:
    with pytest.raises(InvalidError, match="slug"):
        await store.create_category("!!!")
    assert (await store.create_category("!!!", slug="bangs")).slug == "bangs"


# ── Editing ──────────────────────────────────────────────────────────────


async def test_rename_leaves_the_slug_alone(store: Store) -> None:
    formations = await store.resolve_category("formations/sofware-formations")
    renamed = await store.update_category(formations.id, name="Software Formations")
    assert renamed.name == "Software Formations"
    assert renamed.slug == "sofware-formations", "a rename must not break existing links"


async def test_moving_a_subcategory_carries_its_content(store: Store) -> None:
    clips = await store.resolve_category("video/videos-clips")
    await add_work(store, clips.id, "some clip", releases=2)
    audios = await store.resolve_category("audios")
    moved = await store.update_category(clips.id, parent=audios.id)
    assert moved.path == "audios/videos-clips"
    assert moved.works == 1 and moved.releases == 2


async def test_a_subcategory_cannot_move_under_a_subcategory(store: Store) -> None:
    clips = await store.resolve_category("video/videos-clips")
    movies = await store.resolve_category("video/movies")
    with pytest.raises(InvalidError, match="cannot contain"):
        await store.update_category(clips.id, parent=movies.id)


async def test_a_category_with_subcategories_cannot_become_one(store: Store) -> None:
    video = await store.resolve_category("video")
    audios = await store.resolve_category("audios")
    with pytest.raises(InvalidError, match="has subcategories"):
        await store.update_category(video.id, parent=audios.id)


async def test_an_empty_subcategory_can_become_top_level(store: Store) -> None:
    sports = await store.resolve_category("video/sports")
    promoted = await store.update_category(sports.id, parent=0)
    assert promoted.parent == 0 and promoted.kind == ""


async def test_a_subcategory_holding_works_cannot_become_top_level(store: Store) -> None:
    sports = await store.resolve_category("video/sports")
    await add_work(store, sports.id, "a match")
    with pytest.raises(InvalidError, match="holds 1 works"):
        await store.update_category(sports.id, parent=0)


async def test_changing_the_kind_of_a_subcategory_with_works_is_refused(store: Store) -> None:
    """Its titles were recognised under the old kind."""
    movies = await store.resolve_category("video/movies")
    await add_work(store, movies.id, "furiosa 2024")
    with pytest.raises(InvalidError, match="recognised as movie"):
        await store.update_category(movies.id, kind="series")


async def test_changing_the_kind_of_an_empty_subcategory_is_fine(store: Store) -> None:
    sports = await store.resolve_category("video/sports")
    assert (await store.update_category(sports.id, kind="series")).kind == "series"


# ── Deleting ─────────────────────────────────────────────────────────────


async def test_a_top_level_category_with_subcategories_cannot_be_deleted(store: Store) -> None:
    video = await store.resolve_category("video")
    with pytest.raises(InvalidError, match="subcategories"):
        await store.delete_category(video.id)


async def test_an_empty_subcategory_is_deleted(store: Store) -> None:
    sports = await store.resolve_category("video/sports")
    await store.delete_category(sports.id)
    with pytest.raises(NotFoundError):
        await store.get_category(sports.id)


async def test_a_subcategory_holding_works_needs_somewhere_to_put_them(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    await add_work(store, movies.id, "furiosa 2024")
    with pytest.raises(InvalidError, match="say where they go"):
        await store.delete_category(movies.id)


async def test_deleting_to_unsorted_keeps_every_release(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    await add_work(store, movies.id, "furiosa 2024", releases=3)
    await store.delete_category(movies.id, move_to=UNSORTED)
    assert await store.fetch_value("SELECT COUNT(*) FROM works") == 0
    assert (
        await store.fetch_value(
            "SELECT COUNT(*) FROM releases WHERE work_id IS NULL AND placed_by = ''"
        )
        == 3
    )


async def test_deleting_into_another_subcategory_merges_same_titles(store: Store) -> None:
    docs = await store.resolve_category("video/documentaries")
    movies = await store.resolve_category("video/movies")
    await add_work(store, docs.id, "shared title", releases=2)
    await add_work(store, docs.id, "only in docs")
    kept = await add_work(store, movies.id, "shared title")

    await store.delete_category(docs.id, move_to=str(movies.id))

    after = await store.get_category(movies.id)
    assert after.works == 2
    assert after.releases == 4
    assert await store.fetch_value("SELECT COUNT(*) FROM releases WHERE work_id = ?", (kept,)) == 3


async def test_deleting_into_a_subcategory_of_another_kind_is_refused(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    series = await store.resolve_category("video/series")
    await add_work(store, movies.id, "furiosa 2024")
    with pytest.raises(InvalidError, match="re-sort"):
        await store.delete_category(movies.id, move_to=str(series.id))


async def test_deleting_into_a_top_level_category_is_refused(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    video = await store.resolve_category("video")
    await add_work(store, movies.id, "furiosa 2024")
    with pytest.raises(InvalidError, match="top-level"):
        await store.delete_category(movies.id, move_to=str(video.id))


async def test_deleting_into_itself_is_refused(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    await add_work(store, movies.id, "furiosa 2024")
    with pytest.raises(InvalidError, match="into itself"):
        await store.delete_category(movies.id, move_to=str(movies.id))


# ── The database refuses it too ──────────────────────────────────────────


async def test_the_schema_refuses_content_on_a_top_level_category(store: Store) -> None:
    """The store checks first, but a write that bypasses it — an import, a
    future module, a hand-run query — must hit the same wall."""
    video = await store.resolve_category("video")
    with pytest.raises(sqlite3.IntegrityError, match="subcategory"):
        await store.execute(
            "INSERT INTO works (subcategory_id, kind, work_key, title) VALUES (?, 'movie', 'k', 't')",
            (video.id,),
        )
    with pytest.raises(sqlite3.IntegrityError, match="subcategory"):
        await store.execute(
            "INSERT INTO category_qbit (qbit_category, subcategory_id) VALUES ('x', ?)", (video.id,)
        )


async def test_the_schema_refuses_a_third_level(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    with pytest.raises(sqlite3.IntegrityError, match="cannot contain"):
        await store.execute(
            "INSERT INTO categories (parent_id, name, slug, kind) VALUES (?, 'x', 'x', 'movie')",
            (movies.id,),
        )


async def test_an_unsorted_release_cannot_claim_to_be_placed(store: Store) -> None:
    with pytest.raises(sqlite3.IntegrityError):
        await store.execute(
            "INSERT INTO releases (name, origin, placed_by) VALUES ('x', 'held', 'manual')"
        )


# ── Ignores carried over to the trackers ─────────────────────────────────


async def test_category_ignores_become_tracker_answers(tmp_path, monkeypatch) -> None:
    """Migration 0008 moves ignores from the categories to the trackers: a
    subcategory's carry over as they are, a top-level category's are copied
    to each of its subcategories, and nothing is marked allowed."""
    from tm.store import base

    real = base.load_migrations
    monkeypatch.setattr(base, "load_migrations", lambda: [m for m in real() if m.version < 8])
    path = str(tmp_path / "tm.db")
    async with await Store.open(path) as st:
        hd = await st.upsert_tracker(Tracker(slug="hd", name="HD"))
        flac = await st.upsert_tracker(Tracker(slug="flac", name="FLAC"))
        video = (await st.resolve_category("video")).id
        movies = (await st.resolve_category("video/movies")).id
        await st.execute(
            "INSERT INTO category_ignores (category_id, tracker_id) VALUES (?, ?), (?, ?), (?, ?)",
            (video, flac, movies, flac, movies, hd),
        )
        video_subs = [c.path for c in (await st.resolve_category("video")).children]

    monkeypatch.setattr(base, "load_migrations", real)
    async with await Store.open(path) as st:
        rows = await st.fetch_all(
            """SELECT k.slug, p.slug || '/' || c.slug, s.state FROM tracker_subcategories s
               JOIN trackers k ON k.id = s.tracker_id
               JOIN categories c ON c.id = s.subcategory_id
               JOIN categories p ON p.id = c.parent_id"""
        )
        assert sorted(map(tuple, rows)) == sorted(
            [("flac", sub, "ignored") for sub in video_subs] + [("hd", "video/movies", "ignored")]
        )
        tables = await st.fetch_all(
            "SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'category_ignores'"
        )
        assert tables == []


# ── qBittorrent mapping ──────────────────────────────────────────────────


async def test_a_primary_and_its_aliases(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    after = await store.set_category_qbit(
        movies.id, "video-films", ["video-films.cross", "video-films-dl"]
    )
    assert [(q.name, q.primary) for q in after.qbit] == [
        ("video-films", True),
        ("video-films-dl", False),
        ("video-films.cross", False),
    ]


async def test_a_name_belongs_to_one_subcategory(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    series = await store.resolve_category("video/series")
    await store.set_category_qbit(movies.id, "video-films", [])
    with pytest.raises(DuplicateError, match="'video-films' is mapped to video/movies"):
        await store.set_category_qbit(series.id, "video-tv", ["video-films"])
    assert (await store.get_category(series.id)).qbit == [], "nothing half-applied"


async def test_mapping_a_new_primary_demotes_the_old_one(store: Store) -> None:
    mac = await store.resolve_category("applications/applications-mac")
    await store.map_qbit(mac.id, "apple-apps", primary=True)
    after = await store.map_qbit(mac.id, "apps-mac", primary=True)
    assert [(q.name, q.primary) for q in after.qbit] == [
        ("apps-mac", True),
        ("apple-apps", False),
    ]


async def test_only_a_subcategory_can_be_mapped(store: Store) -> None:
    video = await store.resolve_category("video")
    with pytest.raises(InvalidError, match="top-level"):
        await store.map_qbit(video.id, "video")
    with pytest.raises(InvalidError, match="top-level"):
        await store.set_category_qbit(video.id, "video", [])


async def test_unmap(store: Store) -> None:
    movies = await store.resolve_category("video/movies")
    await store.map_qbit(movies.id, "video-films")
    await store.unmap_qbit("video-films")
    assert (await store.get_category(movies.id)).qbit == []
    with pytest.raises(NotFoundError):
        await store.unmap_qbit("video-films")


async def test_names_in_use_show_what_they_map_to(store: Store, seeded) -> None:
    movies = await store.resolve_category("video/movies")
    await store.map_qbit(movies.id, "films", primary=True)
    in_use = {q.name: q for q in await store.qbit_categories_in_use()}
    assert in_use["films"].torrents == 3, "counted per (instance, torrent) row"
    assert in_use["films"].path == "video/movies"
    assert in_use["music"].subcategory == 0 and in_use["music"].path == ""


async def test_uncategorised_torrents_are_not_a_name_in_use(store: Store, seeded) -> None:
    await store.upsert_torrents(seeded["a"].id, [Torrent(hash="eeee5555", name="x", category="")])
    assert "" not in {q.name for q in await store.qbit_categories_in_use()}
