"""Torrent reads, filters and keyset pagination.

The load-bearing test here is ``test_where_and_matches_agree``. The SSE hub
evaluates ``Filter.matches`` per connection to decide whether a change is
worth sending, while the table underneath was populated by ``Filter.where``.
If the two disagree, live updates contradict the list they are updating —
and that looks like a rendering bug, a long way from the cause.
"""

from __future__ import annotations

import pytest

from tm.models import Instance, Torrent, TorrentRef
from tm.store import Filter, NotFoundError, Store, StoreError


async def all_torrents(store: Store, f: Filter | None = None) -> list[Torrent]:
    return (await store.query_torrents(f or Filter())).items


# ── Basic reads ──────────────────────────────────────────────────────────


async def test_query_returns_everything_by_default(store: Store, seeded) -> None:
    page = await store.query_torrents(Filter())
    assert page.total == 5
    assert len(page.items) == 5
    assert page.revision > 0


async def test_rows_carry_the_instance_name(store: Store, seeded) -> None:
    names = {t.instance_name for t in await all_torrents(store)}
    assert names == {"seedbox-nl", "home"}


async def test_tags_round_trip_through_the_comma_column(store: Store, seeded) -> None:
    by_hash = {(t.instance, t.hash): t for t in await all_torrents(store)}
    assert by_hash[(seeded["a"].id, "aaaa1111")].tags == ["keep", "hd"]
    assert by_hash[(seeded["a"].id, "cccc3333")].tags == []


async def test_get_torrent(store: Store, seeded) -> None:
    t = await store.get_torrent(TorrentRef(instance=seeded["a"].id, hash="bbbb2222"))
    assert t.name == "Some.Album.FLAC"
    assert t.category == "music"


async def test_get_torrent_missing(store: Store, seeded) -> None:
    with pytest.raises(NotFoundError):
        await store.get_torrent(TorrentRef(instance=seeded["a"].id, hash="nope"))


async def test_cross_seed_count_counts_instances_not_rows(store: Store, seeded) -> None:
    """The same infohash on two instances is a cross-seed, not a duplicate."""
    shared = await store.get_torrent(TorrentRef(instance=seeded["a"].id, hash="aaaa1111"))
    alone = await store.get_torrent(TorrentRef(instance=seeded["a"].id, hash="bbbb2222"))
    assert shared.cross_seed_count == 2
    assert alone.cross_seed_count == 1


async def test_upsert_updates_rather_than_duplicating(store: Store, seeded) -> None:
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="aaaa1111", name="Renamed", size=1, state="uploading")]
    )
    page = await store.query_torrents(Filter(instances=[seeded["a"].id]))
    assert page.total == 3
    assert any(t.name == "Renamed" for t in page.items)


async def test_upsert_clears_the_stale_flag(store: Store, seeded) -> None:
    """A row coming back from a poll is, by definition, not stale."""
    await store.mark_instance_stale(seeded["a"].id, True)
    assert all(t.stale for t in await all_torrents(store, Filter(instances=[seeded["a"].id])))
    await store.upsert_torrents(
        seeded["a"].id, [Torrent(hash="aaaa1111", name="x", size=1, state="uploading")]
    )
    refreshed = await store.get_torrent(TorrentRef(instance=seeded["a"].id, hash="aaaa1111"))
    assert refreshed.stale is False


async def test_delete_torrents(store: Store, seeded) -> None:
    await store.delete_torrents(seeded["a"].id, ["aaaa1111", "bbbb2222"])
    assert (await store.query_torrents(Filter())).total == 3
    # The cross-seed on the other instance survives.
    assert await store.get_torrent(TorrentRef(instance=seeded["b"].id, hash="aaaa1111"))


async def test_instance_hashes(store: Store, seeded) -> None:
    assert await store.instance_hashes(seeded["a"].id) == {"aaaa1111", "bbbb2222", "cccc3333"}


async def test_deleting_an_instance_cascades_to_its_torrents(store: Store, seeded) -> None:
    await store.delete_instance(seeded["a"].id)
    assert (await store.query_torrents(Filter())).total == 2


# ── Filters ──────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("f", "expected"),
    [
        (Filter(categories=["films"]), 3),
        (Filter(categories=["films", "tv"]), 4),
        (Filter(states=["uploading"]), 2),
        (Filter(groups=["paused"]), 1),
        (Filter(groups=["seeding"]), 3),
        (Filter(tags=["keep"]), 2),
        (Filter(tags=["hd"]), 1),
        (Filter(tags=["keep", "hd"]), 1),
        (Filter(ratio_lt=1.0), 3),
        (Filter(ratio_gt=1.0), 2),
        (Filter(added_after=1700002500), 2),
        (Filter(added_before=1700001500), 2),
        (Filter(cross_seed=True), 2),
        (Filter(cross_seed=False), 3),
        # Big.Movie is on both instances, so it counts twice: rows, not releases.
        (Filter(query="Movie"), 3),
    ],
)
async def test_filters(store: Store, seeded, f: Filter, expected: int) -> None:
    assert (await store.query_torrents(f)).total == expected


async def test_instance_filter(store: Store, seeded) -> None:
    assert (await store.query_torrents(Filter(instances=[seeded["a"].id]))).total == 3


async def test_short_query_falls_back_to_like(store: Store, seeded) -> None:
    """Under three characters a prefix match is what the user means, and
    FTS5 would return nothing useful."""
    # Two rows, because Big.Movie is cross-seeded onto both instances.
    assert (await store.query_torrents(Filter(query="Bi"))).total == 2


async def test_tag_filter_does_not_match_a_prefix(store: Store, seeded) -> None:
    """The tags column is comma-joined, so "hd" must not match "hdr"."""
    await store.upsert_torrents(
        seeded["a"].id,
        [Torrent(hash="eeee5555", name="x", size=1, state="uploading", tags=["hdr"])],
    )
    assert (await store.query_torrents(Filter(tags=["hd"]))).total == 1


async def test_fts_tolerates_punctuation_in_a_release_name(store: Store, seeded) -> None:
    """An unquoted release name is full of characters FTS5 reads as
    operators; the tokens are quoted so search does not simply error."""
    for query in ["Big.Movie", "Movie.2024", "S01", "2160p"]:
        await store.query_torrents(Filter(query=query))  # must not raise


async def test_unknown_sort_is_rejected_not_interpolated(store: Store) -> None:
    with pytest.raises(StoreError, match="unknown sort"):
        await store.query_torrents(Filter(sort="name; DROP TABLE torrents"))


@pytest.mark.parametrize("field", sorted(__import__("tm.store", fromlist=["x"]).SORT_COLUMNS))
async def test_every_sort_field_works_in_both_directions(store: Store, seeded, field: str) -> None:
    assert (await store.query_torrents(Filter(sort=field))).total == 5
    assert (await store.query_torrents(Filter(sort=f"-{field}"))).total == 5


# ── Pagination ───────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    "sort", ["name", "-name", "size", "-size", "added_on", "-added_on", "ratio", "category"]
)
async def test_pagination_covers_every_row_exactly_once(store: Store, seeded, sort: str) -> None:
    """Keyset paging on (sort column, instance, hash). The tuple is unique,
    so pages cannot repeat or skip — including on a tie-heavy column like
    category, where three rows share a value."""
    seen: list[tuple[int, str]] = []
    cursor = ""
    for _ in range(20):
        page = await store.query_torrents(Filter(sort=sort, limit=2, cursor=cursor))
        seen.extend((t.instance, t.hash) for t in page.items)
        if not page.next_cursor:
            break
        cursor = page.next_cursor
    assert len(seen) == 5, f"{sort}: got {len(seen)} rows"
    assert len(set(seen)) == 5, f"{sort}: repeated a row"


async def test_pagination_preserves_the_filter(store: Store, seeded) -> None:
    seen = []
    cursor = ""
    for _ in range(10):
        page = await store.query_torrents(Filter(categories=["films"], limit=1, cursor=cursor))
        assert page.total == 3
        seen.extend(t.hash for t in page.items)
        if not page.next_cursor:
            break
        cursor = page.next_cursor
    assert len(seen) == 3


async def test_total_ignores_the_page_limit(store: Store, seeded) -> None:
    page = await store.query_torrents(Filter(limit=2))
    assert len(page.items) == 2
    assert page.total == 5


async def test_a_corrupt_cursor_is_an_error_not_a_silent_reset(store: Store, seeded) -> None:
    with pytest.raises(StoreError, match="cursor"):
        await store.query_torrents(Filter(cursor="!!!not base64!!!"))


async def test_limit_is_capped(store: Store, seeded) -> None:
    assert Filter(limit=99999).effective_limit() == 1000
    assert Filter(limit=0).effective_limit() == 200


# ── where() and matches() must agree ─────────────────────────────────────

FILTERS = [
    Filter(),
    Filter(categories=["films"]),
    Filter(categories=["films", "tv"]),
    Filter(states=["uploading"]),
    Filter(groups=["seeding"]),
    Filter(groups=["paused"]),
    Filter(tags=["keep"]),
    Filter(tags=["keep", "hd"]),
    Filter(ratio_lt=1.0),
    Filter(ratio_gt=1.0),
    Filter(added_after=1700002500),
    Filter(added_before=1700001500),
    Filter(unregistered=False),
    Filter(stale=False),
    Filter(cross_seed=True),
    Filter(cross_seed=False),
    Filter(query="Movie"),
    Filter(categories=["films"], ratio_gt=1.0),
]


@pytest.mark.parametrize("f", FILTERS, ids=lambda f: str(f)[:60])
async def test_where_and_matches_agree(store: Store, seeded, f: Filter) -> None:
    """The SSE hub filters in memory; the table was filtered in SQL. If
    these disagree, live updates contradict the list under them."""
    from_sql = {(t.instance, t.hash) for t in (await store.query_torrents(f)).items}
    everything = await all_torrents(store)
    from_memory = {(t.instance, t.hash) for t in everything if f.matches(t)}
    assert from_sql == from_memory


async def test_tracker_filter_agrees_too(store: Store, seeded) -> None:
    """Tracker attribution comes from a join in SQL and a nested object in
    memory, so it is the arm most likely to drift."""
    from tm.models import TorrentRef, TorrentTracker

    await store.set_torrent_trackers(
        TorrentRef(instance=seeded["a"].id, hash="aaaa1111"),
        [
            TorrentTracker(
                url="https://tracker.hd.example/x/announce", host="tracker.hd.example", status=2
            )
        ],
    )
    f = Filter(trackers=["hd"])
    from_sql = {(t.instance, t.hash) for t in (await store.query_torrents(f)).items}
    from_memory = {(t.instance, t.hash) for t in await all_torrents(store) if f.matches(t)}
    assert from_sql == from_memory == {(seeded["a"].id, "aaaa1111")}


# ── Notes and facets ─────────────────────────────────────────────────────


async def test_note_round_trip_and_delete(store: Store, seeded) -> None:
    ref = TorrentRef(instance=seeded["a"].id, hash="aaaa1111")
    await store.set_note(ref, "keep until March")
    assert (await store.get_torrent(ref)).note == "keep until March"
    await store.set_note(ref, "   ")
    assert (await store.get_torrent(ref)).note == ""


async def test_existing_refs_splits_found_from_missing(store: Store, seeded) -> None:
    """Every write path calls this first: an unknown target must fail the
    request before anything is sent to an instance."""
    found, missing = await store.existing_refs(
        [
            TorrentRef(instance=seeded["a"].id, hash="aaaa1111"),
            TorrentRef(instance=seeded["a"].id, hash="ffff9999"),
        ]
    )
    assert [r.hash for r in found] == ["aaaa1111"]
    assert [r.hash for r in missing] == ["ffff9999"]


async def test_cross_seed_instances(store: Store, seeded) -> None:
    assert sorted(await store.cross_seed_instances("aaaa1111")) == sorted(
        [seeded["a"].id, seeded["b"].id]
    )


async def test_facets(store: Store, seeded) -> None:
    assert await store.distinct_values("category") == ["films", "music", "tv"]
    assert await store.all_tags() == ["hd", "keep"]


async def test_torrents_by_hashes(store: Store, seeded) -> None:
    rows = await store.torrents_by_hashes(seeded["a"].id, ["aaaa1111", "cccc3333"])
    assert {t.hash for t in rows} == {"aaaa1111", "cccc3333"}


# ── Instances ────────────────────────────────────────────────────────────


async def test_instance_password_round_trips_encrypted(store: Store) -> None:
    created = await store.create_instance(
        Instance(name="x", base_url="http://x.test", username="u", password="s3cret")
    )
    assert (await store.get_instance(created.id)).password == "s3cret"


async def test_instance_password_is_not_stored_in_clear(store: Store) -> None:
    created = await store.create_instance(
        Instance(name="x", base_url="http://x.test", password="s3cret")
    )
    raw = await store.fetch_value("SELECT password_enc FROM instances WHERE id = ?", (created.id,))
    assert b"s3cret" not in raw


async def test_a_ciphertext_cannot_be_moved_between_instances(store: Store) -> None:
    """The associated data binds each secret to its row."""
    one = await store.create_instance(Instance(name="one", base_url="http://1.test", password="a"))
    two = await store.create_instance(Instance(name="two", base_url="http://2.test", password="b"))
    stolen = await store.fetch_value("SELECT password_enc FROM instances WHERE id = ?", (one.id,))
    await store.execute("UPDATE instances SET password_enc = ? WHERE id = ?", (stolen, two.id))
    assert (await store.get_instance(two.id)).undecryptable is True


async def test_empty_password_keeps_the_stored_one(store: Store) -> None:
    """The UI never round-trips a password, so an empty one means "leave it"."""
    created = await store.create_instance(
        Instance(name="x", base_url="http://x.test", password="keepme")
    )
    created.password = ""
    created.name = "renamed"
    await store.update_instance(created)
    assert (await store.get_instance(created.id)).password == "keepme"


async def test_duplicate_instance_name_is_reported_clearly(store: Store) -> None:
    from tm.store import DuplicateError

    await store.create_instance(Instance(name="dupe", base_url="http://a.test"))
    with pytest.raises(DuplicateError, match="dupe"):
        await store.create_instance(Instance(name="dupe", base_url="http://b.test"))


async def test_resolve_instance_by_id_or_name(store: Store, seeded) -> None:
    assert (await store.resolve_instance("seedbox-nl")).id == seeded["a"].id
    assert (await store.resolve_instance(str(seeded["a"].id))).id == seeded["a"].id


async def test_instance_totals(store: Store, seeded) -> None:
    by_name = {i.name: i for i in await store.list_instances()}
    assert by_name["seedbox-nl"].torrents == 3
    assert by_name["home"].torrents == 2
