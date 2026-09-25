"""The sync-sharewood import, against a fixture laid out like the real
checkout: webserver.sqlite3, la-cale-pres/<id>/, torrents-lacale/<hash>.torrent."""

from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import pytest

from tm.library import sharewood
from tm.models import Instance, Torrent, Tracker
from tm.store import Store
from tm.torrentfile.bencode import encode
from tm.torrentfile.meta import parse_meta

HELD = "a" * 40
SHOW_TORR9 = "https://torr9.net/torrents/101"
LACALE_HASH = "c" * 40


def _row(rid: int, name: str, cat: str, sub: str, **raw: object) -> tuple:
    body = {
        "id": rid,
        "name": name,
        "size_bytes": 1000 + rid,
        "url_sharewood": f"https://www.sharewood.tv/torrents/x.{rid}",
        **raw,
    }
    return (str(rid), name, "done", cat, sub, json.dumps(body), 0.0, 0.0, 1777875748.7)


@pytest.fixture
def checkout(tmp_path: Path) -> Path:
    root = tmp_path / "sync-sharewood"
    root.mkdir()
    db = sqlite3.connect(root / "webserver.sqlite3")
    db.execute(
        """CREATE TABLE web_torrents (id TEXT PRIMARY KEY, name TEXT NOT NULL, status TEXT NOT NULL,
             category TEXT, subcategory TEXT, raw_json TEXT NOT NULL, created_at REAL NOT NULL,
             updated_at REAL NOT NULL, synced_at REAL NOT NULL, uploader_id INTEGER, tag TEXT)"""
    )
    db.executemany(
        "INSERT INTO web_torrents (id, name, status, category, subcategory, raw_json, created_at, "
        "updated_at, synced_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
        [
            _row(100, "Big.Movie.2024.1080p", "Vidéos", "Films", sharewood_hash=HELD.upper()),
            _row(
                101,
                "Some.Show.S01E02.1080p",
                "Vidéos",
                "Series",
                url_torr9=SHOW_TORR9,
                url_lacale="https://la-cale.space/t/101",
                calewood_hash="b" * 40,
            ),
            _row(
                102,
                "Some.Anime.S01E01.1080p",
                "Vidéos",
                "Animes",
                lacale_tmdb_id="27008",
                lacale_tmdb_type="TV",
            ),
            _row(103, "Junk", "cat", "sub"),
            _row(
                104,
                "[BD] Druuna - Tome 1 - 1985 [cbr]",
                "Ebooks",
                "BDs",
                lacale_hash=LACALE_HASH,
                content_hash="d" * 40,
            ),
        ],
    )
    db.commit()
    db.close()

    pres = root / "la-cale-pres" / "104"
    pres.mkdir(parents=True)
    (pres / "sharewood.txt").write_text("[b]Druuna[/b]\nThe Sharewood description.")
    (pres / "lacale.txt").write_text("[center]The La Cale description.[/center]")
    # An NFO in code page 437, box-drawing and all.
    (pres / "sharewood.original.nfo").write_bytes("╔══ Druuna ══╗".encode("cp437"))
    (pres / "lacale_title.txt").write_text("Serpieri.Druuna.T01.1985.FRENCH.CBR\n")

    torrents = root / "torrents-lacale"
    torrents.mkdir()
    info = {
        b"name": b"Druuna",
        b"piece length": 16384,
        b"pieces": b"\x00" * 20,
        b"files": [
            {b"length": 100, b"path": [b"01.jpg"]},
            {b"length": 200, b"path": [b"02.jpg"]},
        ],
    }
    (torrents / f"{LACALE_HASH}.torrent").write_bytes(encode({b"info": info}))
    return root


@pytest.fixture
async def held(store: Store) -> Instance:
    """One torrent on an instance, whose infohash the catalogue knows."""
    instance = await store.create_instance(
        Instance(name="box", base_url="http://box.test", username="u", password="p")
    )
    await store.upsert_torrents(instance.id, [Torrent(hash=HELD, name="Big.Movie.2024.1080p")])
    await store.sync_held_releases()
    return instance


async def run(store: Store, root: Path, **kw):
    return await sharewood.run(store, root, workers=1, **kw)


# ── A dry run writes nothing ─────────────────────────────────────────────


async def test_a_dry_run_shows_the_plan_and_writes_nothing(store: Store, checkout: Path) -> None:
    before = await store.fetch_value("SELECT COUNT(*) FROM categories")
    report = await run(store, checkout, dry_run=True)
    plan = {(c, s): target for c, s, target, _ in report.plan}
    assert plan[("Vidéos", "Films")] == "video/movies"
    assert plan[("Vidéos", "Animes")] == "video/animes"
    assert plan[("cat", "sub")] == "(skipped)"
    assert report.subcategories_created == ["video/animes"]
    assert await store.fetch_value("SELECT COUNT(*) FROM categories") == before
    assert await store.fetch_value("SELECT COUNT(*) FROM releases") == 0


# ── The import ───────────────────────────────────────────────────────────


async def test_the_import(store: Store, checkout: Path, held) -> None:
    report = await run(store, checkout)
    assert report.rows == 5 and report.skipped == 1
    assert report.created == 3, "rows 101, 102, 104; row 100 joins the held release"
    assert report.joined == 1
    assert report.subcategories_created == ["video/animes"]
    assert (await store.resolve_category("video/animes")).kind == "series"


async def test_a_catalogue_row_joins_the_torrent_you_hold(
    store: Store, checkout: Path, held
) -> None:
    await run(store, checkout)
    release = await store.fetch_one(
        "SELECT id, origin, legacy_id, placed_by FROM releases WHERE legacy_id = 100"
    )
    assert release is not None
    assert (release[1], release[3]) == ("held", "legacy"), "still held, now filed by the import"
    assert (
        await store.fetch_value("SELECT release_id FROM release_hashes WHERE infohash = ?", (HELD,))
        == release[0]
    ), "matched case-insensitively"


async def test_presence_on_each_linked_tracker(store: Store, checkout: Path) -> None:
    await run(store, checkout)
    rows = dict(
        await store.fetch_all(
            """SELECT k.slug, p.url FROM release_presence p JOIN trackers k ON k.id = p.tracker_id
               JOIN releases r ON r.id = p.release_id WHERE r.legacy_id = 101"""
        )
    )
    assert set(rows) == {"sharewood", "torr9", "la-cale"}
    assert rows["torr9"] == SHOW_TORR9
    assert (
        await store.fetch_value(
            "SELECT seen_at FROM release_presence p JOIN releases r ON r.id = p.release_id "
            "WHERE r.legacy_id = 101 LIMIT 1"
        )
        == 1777875748
    ), "dated by the sync"


async def test_an_existing_tracker_is_found_by_host(store: Store, checkout: Path) -> None:
    mine = await store.upsert_tracker(Tracker(slug="torr9-mine", name="Torr9 (mine)"))
    await store.add_tracker_host(mine, "torr9.net")
    await run(store, checkout)
    assert await store.fetch_value("SELECT COUNT(*) FROM trackers WHERE slug = 'torr9'") == 0
    assert (
        await store.fetch_value(
            "SELECT COUNT(*) FROM release_presence WHERE tracker_id = ?", (mine,)
        )
        == 1
    )


async def test_texts_the_nfo_and_the_torrent(store: Store, checkout: Path) -> None:
    await run(store, checkout)
    rid = await store.fetch_value("SELECT id FROM releases WHERE legacy_id = 104")
    texts = dict(
        await store.fetch_all("SELECT kind, body FROM release_texts WHERE release_id = ?", (rid,))
    )
    assert set(texts) == {"sharewood", "lacale", "nfo"}
    assert texts["nfo"] == "╔══ Druuna ══╗", "decoded from code page 437"
    row = await store.fetch_one(
        "SELECT file_count, layout_key, title_hint FROM releases WHERE id = ?", (rid,)
    )
    assert row[0] == 2 and row[1], "the .torrent gave files and a layout"
    assert row[2] == "Serpieri.Druuna.T01.1985.FRENCH.CBR", "the edited title wins"
    hashes = {
        h
        for (h,) in await store.fetch_all(
            "SELECT infohash FROM release_hashes WHERE release_id = ?", (rid,)
        )
    }
    assert LACALE_HASH in hashes
    assert "d" * 40 not in hashes, "content_hash is not an infohash"


async def test_a_folder_whose_row_is_gone_is_attached_by_its_torrent(
    store: Store, checkout: Path
) -> None:
    """A description folder outlives its catalogue row when the row leaves
    Calewood's list. Its .torrent files still name the release: by infohash
    first, then by a layout only one release has."""
    druuna = {
        b"name": b"Druuna",
        b"piece length": 16384,
        b"pieces": b"\x00" * 20,
        b"files": [
            {b"length": 100, b"path": [b"01.jpg"]},
            {b"length": 200, b"path": [b"02.jpg"]},
        ],
    }
    pres = checkout / "la-cale-pres"

    # By infohash: a torrent you hold.
    by_hash = encode(
        {b"info": {**druuna, b"name": b"Held", b"files": [{b"length": 7, b"path": [b"x"]}]}}
    )
    held_hash = parse_meta(by_hash).infohash
    instance = await store.create_instance(
        Instance(name="box", base_url="http://box.test", username="u", password="p")
    )
    await store.upsert_torrents(instance.id, [Torrent(hash=held_hash, name="Held")])
    await store.sync_held_releases()
    (pres / "900").mkdir()
    (pres / "900" / "lacale.txt").write_text("[b]Calewood description of the held one[/b]")
    (pres / "900" / "lacale.torrent").write_bytes(by_hash)

    # By layout: Druuna's files again, re-made with another infohash.
    (pres / "901").mkdir()
    (pres / "901" / "lacale.txt").write_text("the re-upload's description")
    (pres / "901" / "sharewood.torrent").write_bytes(
        encode({b"info": {**druuna, b"source": b"ELSEWHERE"}})
    )

    # Nothing to go on.
    (pres / "902").mkdir()
    (pres / "902" / "lacale.txt").write_text("lost")

    report = await run(store, checkout)
    assert (report.orphans_attached, report.orphans_unmatched) == (2, ["902"])

    held_release = await store.fetch_value(
        "SELECT release_id FROM release_hashes WHERE infohash = ?", (held_hash,)
    )
    assert await store.release_text(held_release, "lacale") == (
        "[b]Calewood description of the held one[/b]"
    )
    druuna_release = await store.fetch_value("SELECT id FROM releases WHERE legacy_id = 104")
    assert await store.release_text(druuna_release, "lacale") == "the re-upload's description"
    assert await store.fetch_value(
        "SELECT source FROM release_hashes WHERE release_id = ? AND source = 'sharewood'",
        (druuna_release,),
    ), "the re-upload's infohash now finds it too"

    again = await run(store, checkout)
    assert (again.orphans_attached, again.orphans_unmatched) == (2, ["902"]), "re-runnable"


async def test_releases_are_filed_by_kind(store: Store, checkout: Path) -> None:
    report = await run(store, checkout)
    assert report.filed == 4
    titles = dict(
        await store.fetch_all(
            """SELECT r.legacy_id, w.title FROM releases r JOIN works w ON w.id = r.work_id"""
        )
    )
    assert titles[101] == "Some Show"
    assert titles[104] == "Serpieri Druuna", "parsed from the hint"


async def test_a_second_run_changes_nothing(store: Store, checkout: Path, held) -> None:
    await run(store, checkout)
    counts = [
        await store.fetch_value(f"SELECT COUNT(*) FROM {table}")
        for table in (
            "releases",
            "release_hashes",
            "release_presence",
            "release_texts",
            "works",
            "categories",
        )
    ]
    again = await run(store, checkout)
    assert (again.created, again.filed, again.subcategories_created) == (0, 0, [])
    assert counts == [
        await store.fetch_value(f"SELECT COUNT(*) FROM {table}")
        for table in (
            "releases",
            "release_hashes",
            "release_presence",
            "release_texts",
            "works",
            "categories",
        )
    ]


async def test_a_manual_filing_survives_a_re_import(store: Store, checkout: Path) -> None:
    await run(store, checkout)
    rid = await store.fetch_value("SELECT id FROM releases WHERE legacy_id = 100")
    docs = (await store.resolve_category("video/documentaries")).id
    await store.assign_releases([rid], docs)
    await run(store, checkout)
    assert (
        await store.fetch_value(
            "SELECT w.subcategory_id FROM releases r JOIN works w ON w.id = r.work_id WHERE r.id = ?",
            (rid,),
        )
        == docs
    )


async def test_the_legacy_database_is_only_read(store: Store, checkout: Path) -> None:
    db_file = checkout / "webserver.sqlite3"
    before = db_file.read_bytes()
    await run(store, checkout)
    assert db_file.read_bytes() == before
    assert not (checkout / "webserver.sqlite3-wal").exists()


async def test_known_tmdb_ids_are_carried_over(store: Store, checkout: Path) -> None:
    report = await run(store, checkout)
    assert report.tmdb_seeded == 1
    row = await store.fetch_one(
        """SELECT w.tmdb_id, w.tmdb_type, w.tmdb_state FROM works w
           JOIN releases r ON r.work_id = w.id WHERE r.legacy_id = 102"""
    )
    assert tuple(row) == (27008, "tv", ""), "an id to fetch, not yet fetched"
