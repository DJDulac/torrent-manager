"""Held torrents → releases → works, and who may move what."""

from __future__ import annotations

import pytest

from tm.models import Torrent, TorrentRef
from tm.store import DuplicateError, InvalidError, NotFoundError, Store, UnsortedFilter


async def sub(store: Store, path: str) -> int:
    return (await store.resolve_category(path)).id


async def release_of(store: Store, infohash: str) -> int:
    return int(
        await store.fetch_value(
            "SELECT release_id FROM release_hashes WHERE infohash = ?", (infohash,)
        )
    )


async def work_of(store: Store, release_id: int) -> int | None:
    return await store.fetch_value("SELECT work_id FROM releases WHERE id = ?", (release_id,))


async def scanned(
    store: Store, infohash: str, layout: str, *, files: int = 1, size: int = 0
) -> None:
    await store.execute(
        """INSERT INTO torrent_content (infohash, status, layout_key, file_count, content_size)
           VALUES (?, 'ok', ?, ?, ?)
           ON CONFLICT(infohash) DO UPDATE SET layout_key = excluded.layout_key,
             file_count = excluded.file_count, content_size = excluded.content_size""",
        (infohash, layout, files, size),
    )


# ── Held torrents become releases ────────────────────────────────────────


async def test_every_held_infohash_becomes_one_release(store: Store, seeded) -> None:
    report = await store.sync_held_releases()
    assert report.created == 4, "aaaa1111 is on two instances but is one release"
    assert await store.fetch_value("SELECT COUNT(*) FROM releases") == 4
    [release] = await store.releases_by_id([await release_of(store, "aaaa1111")])
    assert {c.instance_name for c in release.held} == {"seedbox-nl", "home"}


async def test_sync_is_idempotent(store: Store, seeded) -> None:
    await store.sync_held_releases()
    again = await store.sync_held_releases()
    assert (again.created, again.attached, again.merged) == (0, 0, 0)


async def test_a_new_infohash_with_known_files_joins_the_release(store: Store, seeded) -> None:
    """A re-upload with its own source flag: another infohash, same files."""
    await scanned(store, "aaaa1111", "L-big")
    await store.sync_held_releases()
    await store.upsert_torrents(seeded["a"].id, [Torrent(hash="ffff6666", name="Big.Movie.reup")])
    await scanned(store, "ffff6666", "L-big")
    report = await store.sync_held_releases()
    assert report.attached == 1 and report.created == 0
    assert await release_of(store, "ffff6666") == await release_of(store, "aaaa1111")


async def test_two_releases_found_to_hold_the_same_files_are_merged(store: Store, seeded) -> None:
    """Both were made before either was scanned; the scan reveals they are one."""
    await store.sync_held_releases()
    first, second = await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")
    await scanned(store, "aaaa1111", "L-same", files=3, size=9_000)
    await scanned(store, "cccc3333", "L-same", files=3, size=9_000)
    report = await store.sync_held_releases()
    assert report.merged == 1
    assert (
        await release_of(store, "aaaa1111")
        == await release_of(store, "cccc3333")
        == min(first, second)
    )


async def test_a_merge_keeps_the_placement_with_more_authority(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    manual = await release_of(store, "cccc3333")
    await store.assign_releases([manual], movies)
    await scanned(store, "aaaa1111", "L-same")
    await scanned(store, "cccc3333", "L-same")
    await store.sync_held_releases()
    survivor = await release_of(store, "aaaa1111")
    assert survivor == manual, "the manually filed one survives, though its id is higher"
    assert (
        await store.fetch_value("SELECT placed_by FROM releases WHERE id = ?", (survivor,))
        == "manual"
    )


async def test_a_release_learns_its_files_once_scanned(store: Store, seeded) -> None:
    await store.sync_held_releases()
    await scanned(store, "bbbb2222", "L-album", files=12, size=444)
    assert (await store.sync_held_releases()).backfilled == 1
    [release] = await store.releases_by_id([await release_of(store, "bbbb2222")])
    assert (release.file_count, release.size) == (12, 444)


async def test_a_release_outlives_its_torrent(store: Store, seeded) -> None:
    """An instance briefly missing must not cost the filings made against it."""
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    rid = await release_of(store, "cccc3333")
    await store.assign_releases([rid], movies)
    await store.execute("DELETE FROM torrents WHERE infohash = 'cccc3333'")
    await store.sync_held_releases()
    assert await work_of(store, rid) is not None


# ── The qBittorrent mapping files Unsorted releases ──────────────────────


async def test_a_mapped_category_files_its_releases(store: Store, seeded) -> None:
    movies = await sub(store, "video/movies")
    await store.map_qbit(movies, "films", primary=True)
    report = await store.sync_held_releases()
    assert report.placed == 2, "aaaa1111 and cccc3333 are in 'films'"
    titles = {
        row[0]
        for row in await store.fetch_all(
            "SELECT title || ' ' || year FROM works WHERE subcategory_id = ?", (movies,)
        )
    }
    assert titles == {"Big Movie 2024", "Another Movie 2023"}
    assert (
        await store.fetch_value(
            "SELECT placed_by FROM releases WHERE id = ?", (await release_of(store, "aaaa1111"),)
        )
        == "qbit"
    )


async def test_copies_mapped_to_two_subcategories_are_left_for_a_person(
    store: Store, seeded
) -> None:
    movies, docs = await sub(store, "video/movies"), await sub(store, "video/documentaries")
    await store.map_qbit(movies, "films")
    await store.upsert_torrents(
        seeded["b"].id, [Torrent(hash="aaaa1111", name="Big.Movie.2024.1080p", category="docs")]
    )
    await store.map_qbit(docs, "docs")
    await store.sync_held_releases()
    assert await work_of(store, await release_of(store, "aaaa1111")) is None


async def test_the_mapping_never_moves_a_manual_filing(store: Store, seeded) -> None:
    await store.sync_held_releases()
    docs = await sub(store, "video/documentaries")
    rid = await release_of(store, "aaaa1111")
    await store.assign_releases([rid], docs)
    await store.map_qbit(await sub(store, "video/movies"), "films")
    await store.sync_held_releases()
    work = await work_of(store, rid)
    assert await store.fetch_value("SELECT subcategory_id FROM works WHERE id = ?", (work,)) == docs


async def test_precedence(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies, docs = await sub(store, "video/movies"), await sub(store, "video/documentaries")
    rid = await release_of(store, "aaaa1111")

    assert (await store.assign_releases([rid], movies, placed_by="qbit")).assigned == 1
    # An import outranks the mapping…
    assert (await store.assign_releases([rid], docs, placed_by="legacy")).assigned == 1
    # …but not the other way round,
    assert (await store.assign_releases([rid], movies, placed_by="qbit")).skipped == 1
    # and a person outranks both.
    assert (await store.assign_releases([rid], movies)).assigned == 1
    assert (await store.assign_releases([rid], docs, placed_by="legacy")).skipped == 1


# ── Filing into works ────────────────────────────────────────────────────


async def test_releases_of_one_title_share_a_work(store: Store, seeded) -> None:
    await store.upsert_torrents(
        seeded["a"].id,
        [Torrent(hash="eeee5555", name="Big Movie (2024) MULTi 2160p BluRay x265-QTZ")],
    )
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    report = await store.assign_releases(
        [await release_of(store, "aaaa1111"), await release_of(store, "eeee5555")], movies
    )
    assert report.works_created == 1
    assert await work_of(store, await release_of(store, "aaaa1111")) == await work_of(
        store, await release_of(store, "eeee5555")
    )


async def test_series_releases_keep_their_position(store: Store, seeded) -> None:
    await store.sync_held_releases()
    series = await sub(store, "video/series")
    rid = await release_of(store, "dddd4444")
    await store.assign_releases([rid], series)
    [release] = await store.releases_by_id([rid])
    assert (release.season, release.episode_from) == (1, None)


async def test_filing_into_a_top_level_category_is_refused(store: Store, seeded) -> None:
    await store.sync_held_releases()
    with pytest.raises(InvalidError, match="top-level"):
        await store.assign_releases(
            [await release_of(store, "aaaa1111")], await sub(store, "video")
        )


async def test_filing_an_unknown_release_names_it(store: Store, seeded) -> None:
    with pytest.raises(NotFoundError, match="999"):
        await store.assign_releases([999], await sub(store, "video/movies"))


async def test_unsorting_drops_an_emptied_work_but_keeps_a_locked_one(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    big, other = await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")
    await store.assign_releases([big, other], movies)
    big_work, other_work = await work_of(store, big), await work_of(store, other)
    await store.update_work(other_work, title="Another Movie (renamed)")

    await store.unsort_releases([big, other])
    assert await store.fetch_value("SELECT COUNT(*) FROM works WHERE id = ?", (big_work,)) == 0
    assert await store.fetch_value("SELECT COUNT(*) FROM works WHERE id = ?", (other_work,)) == 1


# ── A work keeps answering to every key it has had ───────────────────────


async def test_a_renamed_work_still_catches_releases_under_its_old_title(
    store: Store, seeded
) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.assign_releases([await release_of(store, "aaaa1111")], movies)
    work = await work_of(store, await release_of(store, "aaaa1111"))
    await store.update_work(work, title="The Big Movie")

    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="eeee5555", name="Big.Movie.2024.720p")]
    )
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="ffff6666", name="The.Big.Movie.2024.2160p")]
    )
    await store.sync_held_releases()
    await store.assign_releases(
        [await release_of(store, "eeee5555"), await release_of(store, "ffff6666")], movies
    )
    assert await work_of(store, await release_of(store, "eeee5555")) == work
    assert await work_of(store, await release_of(store, "ffff6666")) == work


async def test_a_merged_away_title_keeps_finding_the_merged_work(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.assign_releases(
        [await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")], movies
    )
    into = await work_of(store, await release_of(store, "aaaa1111"))
    away = await work_of(store, await release_of(store, "cccc3333"))
    await store.merge_works(into, [away])

    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="eeee5555", name="Another.Movie.2023.720p")]
    )
    await store.sync_held_releases()
    await store.assign_releases([await release_of(store, "eeee5555")], movies)
    assert await work_of(store, await release_of(store, "eeee5555")) == into


async def test_renaming_onto_an_existing_title_says_merge(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.assign_releases(
        [await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")], movies
    )
    work = await work_of(store, await release_of(store, "cccc3333"))
    with pytest.raises(DuplicateError, match="merge"):
        await store.update_work(work, title="Big Movie", year=2024)


async def test_merging_across_subcategories_is_refused(store: Store, seeded) -> None:
    await store.sync_held_releases()
    await store.assign_releases(
        [await release_of(store, "aaaa1111")], await sub(store, "video/movies")
    )
    await store.assign_releases(
        [await release_of(store, "cccc3333")], await sub(store, "video/documentaries")
    )
    with pytest.raises(InvalidError, match="another subcategory"):
        await store.merge_works(
            await work_of(store, await release_of(store, "aaaa1111")),
            [await work_of(store, await release_of(store, "cccc3333"))],
        )


async def test_moving_a_work_merges_into_the_same_title_there(store: Store, seeded) -> None:
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="eeee5555", name="Big.Movie.2024.720p")]
    )
    await store.sync_held_releases()
    movies, docs = await sub(store, "video/movies"), await sub(store, "video/documentaries")
    await store.assign_releases([await release_of(store, "aaaa1111")], movies)
    await store.assign_releases([await release_of(store, "eeee5555")], docs)
    moving = await work_of(store, await release_of(store, "eeee5555"))
    landed = await store.update_work(moving, subcategory=movies)
    assert landed == await work_of(store, await release_of(store, "aaaa1111"))


async def test_moving_a_work_to_another_kind_is_refused(store: Store, seeded) -> None:
    await store.sync_held_releases()
    await store.assign_releases(
        [await release_of(store, "aaaa1111")], await sub(store, "video/movies")
    )
    with pytest.raises(InvalidError, match="recognises titles as series"):
        await store.update_work(
            await work_of(store, await release_of(store, "aaaa1111")),
            subcategory=await sub(store, "video/series"),
        )


async def test_moving_one_release_by_hand(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    big, other = await release_of(store, "aaaa1111"), await release_of(store, "cccc3333")
    await store.assign_releases([big, other], movies, placed_by="qbit")
    target = await work_of(store, big)
    await store.move_release(other, target)
    assert await work_of(store, other) == target
    assert (
        await store.fetch_value("SELECT placed_by FROM releases WHERE id = ?", (other,)) == "manual"
    )


async def test_work_ignores(store: Store, seeded) -> None:
    await store.sync_held_releases()
    await store.assign_releases(
        [await release_of(store, "aaaa1111")], await sub(store, "video/movies")
    )
    work = await work_of(store, await release_of(store, "aaaa1111"))
    await store.set_work_ignores(work, {"hd": True, "flac": False})
    rows = dict(
        await store.fetch_all(
            """SELECT k.slug, i.ignored FROM work_ignores i JOIN trackers k ON k.id = i.tracker_id
               WHERE i.work_id = ?""",
            (work,),
        )
    )
    assert rows == {"hd": 1, "flac": 0}
    await store.set_work_ignores(work, {"hd": None})
    assert (
        await store.fetch_value("SELECT COUNT(*) FROM work_ignores WHERE work_id = ?", (work,)) == 1
    )
    with pytest.raises(InvalidError, match="nope"):
        await store.set_work_ignores(work, {"nope": True})


# ── The Unsorted list ────────────────────────────────────────────────────


async def test_unsorted_filters(store: Store, seeded) -> None:
    await store.sync_held_releases()
    everything = await store.unsorted_releases(UnsortedFilter())
    assert everything.total == 4
    assert (await store.unsorted_releases(UnsortedFilter(qbit="films"))).total == 2
    assert (await store.unsorted_releases(UnsortedFilter(query="album"))).total == 1
    assert (await store.unsorted_releases(UnsortedFilter(instance=seeded["b"].id))).total == 2
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="eeee5555", name="Loose", category="")]
    )
    await store.sync_held_releases()
    assert (await store.unsorted_releases(UnsortedFilter(qbit="-"))).total == 1


async def test_unsorted_pages_without_repeats(store: Store, seeded) -> None:
    await store.sync_held_releases()
    seen: list[int] = []
    cursor = ""
    while True:
        page = await store.unsorted_releases(UnsortedFilter(limit=1, cursor=cursor))
        seen += [r.id for r in page.items]
        if not page.next_cursor:
            break
        cursor = page.next_cursor
    assert len(seen) == len(set(seen)) == 4


async def test_filed_releases_leave_the_unsorted_list(store: Store, seeded) -> None:
    await store.sync_held_releases()
    await store.assign_releases(
        [await release_of(store, "aaaa1111")], await sub(store, "video/movies")
    )
    assert (await store.unsorted_releases(UnsortedFilter())).total == 3


async def test_filing_by_filter(store: Store, seeded) -> None:
    await store.sync_held_releases()
    ids = await store.unsorted_ids(UnsortedFilter(qbit="films"))
    assert len(ids) == 2
    assert (await store.assign_releases(ids, await sub(store, "video/movies"))).assigned == 2


# ── Writing the category back to qBittorrent ─────────────────────────────


async def test_filing_reports_torrents_whose_category_disagrees(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.set_category_qbit(movies, "video-films", ["films"])
    album = await release_of(store, "bbbb2222")
    report = await store.assign_releases([album, await release_of(store, "aaaa1111")], movies)
    # "films" is an alias, so aaaa1111 already agrees; only the album is off.
    assert [(w.ref, w.current, w.target) for w in report.write_back] == [
        (TorrentRef(instance=seeded["a"].id, hash="bbbb2222"), "music", "video-films")
    ]
    [release] = await store.releases_by_id([album])
    assert release.qbit_mismatch


async def test_no_primary_means_nothing_to_write(store: Store, seeded) -> None:
    await store.sync_held_releases()
    movies = await sub(store, "video/movies")
    await store.set_category_qbit(movies, "", ["films"])
    report = await store.assign_releases([await release_of(store, "bbbb2222")], movies)
    assert report.write_back == []


async def test_finding_a_work_does_not_scan_the_subcategory(store: Store) -> None:
    """find_work once combined its two lookups with OR, which SQLite cannot
    index: every lookup scanned the subcategory, and the real import —
    19,000 works in Movies — stalled for minutes. Timed rather than
    plan-checked, because the plan is the database's business."""
    import time

    from tm.store.releases import find_work

    movies = await sub(store, "video/movies")
    async with store.transaction() as conn:
        await conn.executemany(
            "INSERT INTO works (subcategory_id, kind, work_key, title) VALUES (?, 'movie', ?, ?)",
            [(movies, f"title {i}|2000", f"Title {i}") for i in range(20_000)],
        )
        await conn.execute(
            "INSERT INTO work_aliases (work_id, work_key) SELECT id, work_key FROM works"
        )
        started = time.perf_counter()
        for i in range(0, 20_000, 40):
            assert await find_work(conn, movies, [f"title {i}|2000", "no such key"]) is not None
        elapsed = time.perf_counter() - started
    assert elapsed < 1.0, f"500 lookups took {elapsed:.2f}s"
