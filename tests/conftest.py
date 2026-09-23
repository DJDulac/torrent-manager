"""Shared fixtures."""

from __future__ import annotations

import pytest

from tm import secret
from tm.models import Instance, Torrent, Tracker
from tm.store import Store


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
