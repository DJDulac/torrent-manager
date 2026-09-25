"""WITH / IGNORED / WITHOUT, lists of works, and one work in full."""

from __future__ import annotations

import sqlite3

import httpx
import pytest

from tm.models import Torrent, Tracker
from tm.store import InvalidError, NotFoundError, Store, WorkFilter


async def sub(store: Store, path: str) -> int:
    return (await store.resolve_category(path)).id


async def release_of(store: Store, infohash: str) -> int:
    return int(
        await store.fetch_value(
            "SELECT release_id FROM release_hashes WHERE infohash = ?", (infohash,)
        )
    )


async def work_of(store: Store, infohash: str) -> int:
    return int(
        await store.fetch_value(
            "SELECT work_id FROM releases WHERE id = ?", (await release_of(store, infohash),)
        )
    )


@pytest.fixture
async def library(store: Store, seeded):
    """Three trackers: hd and flac hold torrents; "extra" holds nothing.
    Big.Movie is held on hd. No tracker has an answer for Movies yet."""
    extra = await store.upsert_tracker(Tracker(slug="extra", name="Extra"))
    await store.execute(
        "UPDATE torrents SET tracker_id = ? WHERE infohash = 'aaaa1111'", (seeded["hd"],)
    )
    await store.execute(
        "UPDATE torrents SET tracker_id = ? WHERE infohash = 'bbbb2222'", (seeded["flac"],)
    )
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.assign_releases(
        [await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")], movies
    )
    return {**seeded, "extra": extra, "movies": movies}


async def take(store: Store, library, sub_id: int, **states: str) -> None:
    """Set trackers' answers for one subcategory, by slug."""
    for slug, state in states.items():
        await store.set_tracker_subcategories(library[slug], {sub_id: state})


async def counts(store: Store, work: int) -> tuple[int, int, int]:
    detail = await store.work_detail(work)
    c = detail.work.trackers
    return c.present, c.ignored, c.missing


def states_of(detail) -> dict[str, tuple[str, str]]:
    return {t.slug: (t.state, t.via) for t in detail.trackers}


# ── The counts ───────────────────────────────────────────────────────────


async def test_every_tracker_is_in_the_universe(store: Store, library) -> None:
    universe = await store.library_universe()
    assert {slug for slug, _ in universe.trackers.values()} == {"hd", "flac", "extra"}


async def test_unset_trackers_are_not_counted(store: Store, library) -> None:
    """With no answers, only presence counts: held on hd is WITH, and
    nothing is IGNORED or WITHOUT."""
    assert await counts(store, await work_of(store, "aaaa1111")) == (1, 0, 0)
    assert await counts(store, await work_of(store, "cccc3333")) == (0, 0, 0)
    detail = await store.work_detail(await work_of(store, "aaaa1111"))
    assert states_of(detail) == {
        "hd": ("present", "held"),
        "extra": ("unset", ""),
        "flac": ("unset", ""),
    }


async def test_allowed_and_absent_is_without(store: Store, library) -> None:
    await take(store, library, library["movies"], hd="allowed", flac="allowed", extra="allowed")
    assert await counts(store, await work_of(store, "aaaa1111")) == (1, 0, 2)
    assert await counts(store, await work_of(store, "cccc3333")) == (0, 0, 3)


async def test_ignored_and_absent_is_ignored(store: Store, library) -> None:
    await take(store, library, library["movies"], flac="ignored", extra="allowed")
    assert await counts(store, await work_of(store, "aaaa1111")) == (1, 1, 1)
    detail = await store.work_detail(await work_of(store, "aaaa1111"))
    assert states_of(detail)["flac"] == ("ignored", "tracker")
    assert states_of(detail)["extra"] == ("missing", "tracker")


async def test_an_answer_for_another_subcategory_does_not_apply(store: Store, library) -> None:
    await take(store, library, await sub(store, "video/series"), flac="ignored", extra="allowed")
    assert await counts(store, await work_of(store, "aaaa1111")) == (1, 0, 0)


async def test_presence_beats_an_ignore(store: Store, library) -> None:
    """Held on hd, and hd ignores Movies: it is present, once."""
    await take(store, library, library["movies"], hd="ignored")
    assert await counts(store, await work_of(store, "aaaa1111")) == (1, 0, 0)


async def test_a_work_override_works_both_ways(store: Store, library) -> None:
    """flac ignores Movies, but this title counts it; extra is unset, but
    this title ignores it."""
    work = await work_of(store, "aaaa1111")
    await take(store, library, library["movies"], flac="ignored")
    await store.set_work_ignores(work, {"flac": False, "extra": True})
    assert await counts(store, work) == (1, 1, 1)
    detail = await store.work_detail(work)
    assert {t.slug: (t.state, t.via, t.override) for t in detail.trackers} == {
        "hd": ("present", "held", None),
        "flac": ("missing", "work", False),
        "extra": ("ignored", "work", True),
    }


async def test_trackers_are_listed_present_missing_ignored_unset(store: Store, library) -> None:
    more = await store.upsert_tracker(Tracker(slug="more", name="More"))
    await take(store, {**library, "more": more}, library["movies"], flac="ignored", more="allowed")
    detail = await store.work_detail(await work_of(store, "aaaa1111"))
    assert [t.state for t in detail.trackers] == ["present", "missing", "ignored", "unset"]


async def test_imported_presence_counts_and_is_dated(store: Store, library) -> None:
    work = await work_of(store, "cccc3333")
    await store.execute(
        """INSERT INTO release_presence (release_id, tracker_id, url, source, seen_at)
           VALUES (?, ?, 'https://extra.example/t/1', 'sharewood', 1700000000)""",
        (await release_of(store, "cccc3333"), library["extra"]),
    )
    assert await counts(store, work) == (1, 0, 0), "present on an unset tracker is still WITH"
    [extra] = [t for t in (await store.work_detail(work)).trackers if t.slug == "extra"]
    assert (extra.state, extra.via, extra.seen_at) == ("present", "imported", 1700000000)


async def test_held_wins_over_imported_for_the_same_tracker(store: Store, library) -> None:
    work = await work_of(store, "aaaa1111")
    await take(store, library, library["movies"], hd="allowed", flac="allowed")
    await store.execute(
        """INSERT INTO release_presence (release_id, tracker_id, url, source, seen_at)
           VALUES (?, ?, '', 'sharewood', 1)""",
        (await release_of(store, "aaaa1111"), library["hd"]),
    )
    [hd] = [t for t in (await store.work_detail(work)).trackers if t.slug == "hd"]
    assert (hd.state, hd.via) == ("present", "held")
    assert await counts(store, work) == (1, 0, 1), "still counted once"


# ── Setting answers ──────────────────────────────────────────────────────


async def test_unset_removes_an_answer(store: Store, library) -> None:
    await take(store, library, library["movies"], flac="allowed")
    await take(store, library, library["movies"], flac="unset")
    assert await store.fetch_value("SELECT COUNT(*) FROM tracker_subcategories") == 0


async def test_answers_are_listed_for_every_subcategory(store: Store, library) -> None:
    await take(store, library, library["movies"], flac="ignored")
    subs = await store.tracker_subcategories(library["flac"])
    assert {s.path: s.state for s in subs}["video/movies"] == "ignored"
    assert {s.state for s in subs if s.path != "video/movies"} == {"unset"}
    assert len(subs) == sum(len(t.children) for t in await store.category_tree())


async def test_a_top_level_category_takes_no_answer(store: Store, library) -> None:
    with pytest.raises(InvalidError, match="top-level"):
        await store.set_tracker_subcategories(
            library["flac"], {await sub(store, "video"): "allowed"}
        )
    with pytest.raises(sqlite3.IntegrityError, match="not top-level"):
        await store.execute(
            "INSERT INTO tracker_subcategories VALUES (?, ?, 'allowed')",
            (library["flac"], await sub(store, "video")),
        )


async def test_an_unknown_state_is_refused(store: Store, library) -> None:
    with pytest.raises(InvalidError, match="unknown state"):
        await store.set_tracker_subcategories(library["flac"], {library["movies"]: "maybe"})
    assert await store.fetch_value("SELECT COUNT(*) FROM tracker_subcategories") == 0


async def test_the_tracker_carries_how_many_it_answered(store: Store, library) -> None:
    await take(store, library, library["movies"], flac="ignored")
    await take(store, library, await sub(store, "video/series"), flac="allowed")
    flac = await store.get_tracker("flac")
    assert (flac.allowed_subcategories, flac.ignored_subcategories) == (1, 1)


# ── Lists ────────────────────────────────────────────────────────────────


async def test_list_rows_carry_their_counts(store: Store, library) -> None:
    page = await store.works_page(WorkFilter(subcategories=[library["movies"]]))
    rows = {row.title: row for row in page.items}
    assert set(rows) == {"Big Movie", "Another Movie"}
    assert rows["Big Movie"].trackers.present == 1
    assert rows["Big Movie"].held and rows["Big Movie"].releases == 1
    assert rows["Big Movie"].path == "video/movies"


async def test_search_finds_a_work_by_a_release_name(store: Store, library) -> None:
    by_title = await store.works_page(WorkFilter(query="another"))
    by_release = await store.works_page(WorkFilter(query="2160p"))
    assert [w.title for w in by_title.items] == ["Another Movie"]
    assert [w.title for w in by_release.items] == ["Another Movie"]


async def test_paging_is_stable(store: Store, library) -> None:
    seen, cursor = [], ""
    while True:
        page = await store.works_page(WorkFilter(limit=1, cursor=cursor))
        seen += [w.id for w in page.items]
        if not page.next_cursor:
            break
        cursor = page.next_cursor
    assert len(seen) == len(set(seen)) == 2


async def test_an_unknown_sort_is_refused(store: Store, library) -> None:
    with pytest.raises(InvalidError, match="unknown sort"):
        await store.works_page(WorkFilter(sort="colour"))


# ── A series in full ─────────────────────────────────────────────────────


async def test_a_series_is_a_tree_of_seasons_and_episodes(store: Store, seeded) -> None:
    names = [
        "Some.Show.S01E01.1080p",
        "Some.Show.S01E02.1080p",
        "Some.Show.S01E02.2160p",
        "Some.Show.S02.COMPLETE.1080p",
        "Some.Show.S01-S03.COMPLETE.720p",
    ]
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash=f"{i:08x}", name=n, size=100) for i, n in enumerate(names)]
    )
    await store.sync_held_releases()
    ids = [await release_of(store, f"{i:08x}") for i in range(len(names))]
    await store.assign_releases(ids, await sub(store, "video/series"))
    detail = await store.work_detail(await work_of(store, "00000000"))

    assert detail.work.title == "Some Show"
    assert (detail.work.seasons, detail.work.episodes) == (2, 2)
    assert detail.work.size == 500, "a series row totals its releases"
    tree = [(g.label, [(e.label, len(e.releases)) for e in g.entries]) for g in detail.groups]
    assert tree == [
        ("Season 1", [("E01", 1), ("E02", 2)]),
        ("Season 2", [("Season pack", 1)]),
        ("Seasons 1–3", [("Season pack", 1)]),
    ]


# ── Texts ────────────────────────────────────────────────────────────────


async def test_a_works_texts_come_in_one_go(store: Store, library) -> None:
    """Imported descriptions and NFOs of every release, and screenshots
    pasted against the content a release carries — nothing of another work."""
    work = await work_of(store, "aaaa1111")
    mine = await release_of(store, "aaaa1111")
    other = await release_of(store, "cccc3333")
    await store.execute("UPDATE releases SET layout_key = 'L1' WHERE id = ?", (mine,))
    await store.execute(
        """INSERT INTO release_texts (release_id, kind, body) VALUES
           (?, 'sharewood', '[b]Big[/b]'), (?, 'nfo', 'NFO'), (?, 'lacale', ''),
           (?, 'sharewood', 'not this one')""",
        (mine, mine, mine, other),
    )
    await store.execute(
        """INSERT INTO content_drafts (layout_key, screenshots, updated_at)
           VALUES ('L1', '[img]https://img.example/1.png[/img]', 1),
                  ('L2', '[img]https://img.example/other.png[/img]', 1)"""
    )
    texts = [(t.release, t.kind, t.body) for t in await store.work_texts(work)]
    assert texts == [
        (mine, "nfo", "NFO"),
        (mine, "screenshots", "[img]https://img.example/1.png[/img]"),
        (mine, "sharewood", "[b]Big[/b]"),
    ], "empty texts are left out"

    with pytest.raises(NotFoundError):
        await store.work_texts(999_999)


# ── Over HTTP ────────────────────────────────────────────────────────────


async def test_list_by_top_level_category_covers_its_subcategories(
    client: httpx.AsyncClient, store: Store, library
) -> None:
    await store.assign_releases(
        [await release_of(store, "dddd4444")], await sub(store, "video/series")
    )
    video = (await client.get("/api/v1/library/works?category=video")).json()
    movies = (await client.get("/api/v1/library/works?category=video/movies")).json()
    assert video["total"] == 3 and movies["total"] == 2
    assert {"present", "ignored", "missing"} <= set(video["items"][0]["trackers"])


async def test_an_empty_top_level_category_lists_nothing(
    client: httpx.AsyncClient, library
) -> None:
    await client.post("/api/v1/library/categories", json={"name": "Empty"})
    body = (await client.get("/api/v1/library/works?category=empty")).json()
    assert body == {"items": [], "total": 0}, "not every work in the library"


async def test_work_detail_over_http(client: httpx.AsyncClient, store: Store, library) -> None:
    work = await work_of(store, "aaaa1111")
    body = (await client.get(f"/api/v1/library/works/{work}")).json()
    assert body["work"]["title"] == "Big Movie"
    assert [t["state"] for t in body["trackers"]] == ["present", "unset", "unset"]
    [release] = body["releases"]
    assert release["held"] and release["trackers"]["present"] == 1


async def test_a_reserved_slug_is_refused(client: httpx.AsyncClient) -> None:
    response = await client.post("/api/v1/library/categories", json={"name": "Work"})
    assert response.status_code == 422
    assert "reserved" in response.json()["error"]["message"]
