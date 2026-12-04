"""Cross-seed: the comparison, the run, adding and the recheck gate.

What matters most is the safety rule: nothing starts that could download
what is held, and nothing a cross-seed removes takes data with it.
"""

from __future__ import annotations

import httpx
import pytest

from tests.fake_crossseed import FakeIndexer, FakeInstance, build_torrent
from tm.content.keys import keys_from, piece_digest
from tm.crossseed.match import LocalFile, PartialRules, compare, local_files
from tm.crossseed.worker import CrossSeed, plan_sources
from tm.models import (
    CONTENT_OK,
    MATCH_EXACT,
    MATCH_NONE,
    MATCH_PARTIAL,
    MATCH_PROVEN,
    Content,
    CrossSeedFilters,
    CrossSeedSettings,
    Instance,
    Torrent,
    TorrentRef,
    TorrentTracker,
    Tracker,
)
from tm.qbit import Pool
from tm.store import InvalidError, Store
from tm.torrentfile import parse_meta

GIB = 1024**3
FILES = [("Show.S01E01.mkv", 2 * GIB), ("Show.S01E02.mkv", 2 * GIB), ("show.nfo", 4000)]
PIECES = b"\x07" * 40


def held(name: str = "Show.S01", files=FILES) -> list[LocalFile]:
    return [LocalFile(f"{name}/{p}", s) for p, s in files]


# ── The comparison ───────────────────────────────────────────────────────


def test_the_same_pieces_are_proven_and_pair_by_position() -> None:
    release = parse_meta(build_torrent("Show.S01.FR", FILES, pieces=PIECES))
    result = compare(held(), piece_digest(16384, PIECES), release)
    assert result.kind == MATCH_PROVEN
    assert result.mapping[0] == ("Show.S01.FR/Show.S01E01.mkv", "Show.S01/Show.S01E01.mkv")
    assert result.renamed, "the folder differs"


def test_the_same_sizes_are_exact_whatever_the_names() -> None:
    renamed = [("e1.mkv", 2 * GIB), ("e2.mkv", 2 * GIB), ("info.nfo", 4000)]
    release = parse_meta(build_torrent("Other.Name", renamed))
    result = compare(held(), "a-digest-that-differs", release)
    assert result.kind == MATCH_EXACT and result.fraction == 1
    assert dict(result.mapping)["Other.Name/info.nfo"] == "Show.S01/show.nfo"


def test_a_tie_on_size_is_settled_by_name() -> None:
    swapped = [("Show.S01E02.mkv", 2 * GIB), ("Show.S01E01.mkv", 2 * GIB), ("show.nfo", 4000)]
    release = parse_meta(build_torrent("Show.S01", swapped))
    result = compare(held(), "", release)
    assert result.kind == MATCH_EXACT and not result.renamed
    assert ("Show.S01/Show.S01E02.mkv", "Show.S01/Show.S01E02.mkv") in result.mapping


def test_a_release_without_the_sample_is_still_exact() -> None:
    release = parse_meta(build_torrent("Show.S01", FILES[:2]))
    result = compare(held(), "", release)
    assert result.kind == MATCH_EXACT, "everything it needs is held: nothing to download"


def test_a_missing_small_file_is_partial_only_when_allowed() -> None:
    extra = [*FILES, ("Show.S01.srt", 50_000)]
    release = parse_meta(build_torrent("Show.S01", extra))
    assert compare(held(), "", release).kind == MATCH_NONE
    result = compare(held(), "", release, partial=PartialRules(0.98, 1024 * 1024))
    assert result.kind == MATCH_PARTIAL
    assert result.missing == [("Show.S01/Show.S01.srt", 50_000)]


def test_a_missing_big_file_or_too_little_held_is_no_match() -> None:
    rules = PartialRules(0.98, 1024 * 1024)
    big = parse_meta(build_torrent("Show.S01", [*FILES, ("Show.S01E03.mkv", 2 * GIB)]))
    assert "larger than the small-file limit" in compare(held(), "", big, partial=rules).reason
    strict = PartialRules(1.0, 1024 * 1024)
    small = parse_meta(build_torrent("Show.S01", [*FILES, ("x.srt", 50_000)]))
    assert compare(held(), "", small, partial=strict).kind == MATCH_NONE


def test_padding_is_not_content() -> None:
    padded = [FILES[0], (".pad/1024", 1024), *FILES[1:]]
    release = parse_meta(build_torrent("Show.S01", padded))
    assert compare(held(), "", release).kind == MATCH_EXACT
    files = local_files(
        [
            {"index": 1, "name": "Show.S01/.pad/77", "size": 77},
            {"index": 0, "name": "Show.S01/a.mkv", "size": 9},
            {"index": 2, "name": "Show.S01/empty", "size": 0},
        ]
    )
    assert files == [LocalFile("Show.S01/a.mkv", 9)]


def test_a_single_file_matches_a_folder_holding_it() -> None:
    release = parse_meta(build_torrent("Movie.2024.mkv", [("x", 3 * GIB)], single=True))
    result = compare([LocalFile("Movie.2024/Movie.2024.mkv", 3 * GIB)], "", release)
    assert result.kind == MATCH_EXACT
    assert result.mapping == [("Movie.2024.mkv", "Movie.2024/Movie.2024.mkv")]


# ── A run ────────────────────────────────────────────────────────────────

HELD = build_torrent("Show.S01", FILES, pieces=PIECES, tracker="home")
HELD_HASH = parse_meta(HELD).infohash
CONTENTS = ["e1", "e2", "nfo"]


@pytest.fixture
async def world(store: Store):
    """One instance holding one season, three trackers Prowlarr searches."""
    instance = await store.create_instance(
        Instance(name="box", base_url="http://box.test", username="u", password="p")
    )
    trackers = {}
    for i, slug in enumerate(["home", "hd", "fr"], 1):
        trackers[slug] = await store.upsert_tracker(
            Tracker(slug=slug, name=slug.upper(), prowlarr_id=i)
        )
        await store.add_tracker_host(trackers[slug], f"{slug}.example")
    await store.upsert_torrents(
        instance.id,
        [
            Torrent(
                hash=HELD_HASH,
                name="Show.S01",
                size=4 * GIB + 4000,
                progress=1.0,
                state="uploading",
                save_path="/data/tv",
                category="tv",
            )
        ],
    )
    await store.set_torrent_trackers(
        TorrentRef(instance=instance.id, hash=HELD_HASH),
        [TorrentTracker(url="https://home.example/announce", host="home.example", status=2)],
    )
    keys = keys_from(parse_meta(HELD))
    await store.save_content(
        Content(
            infohash=HELD_HASH,
            status=CONTENT_OK,
            algo=1,
            layout_key=keys.layout,
            loose_key=keys.loose,
            piece_digest=keys.piece_digest,
            piece_length=keys.piece_length,
            file_count=keys.file_count,
            content_size=keys.content_size,
        )
    )
    qbit = FakeInstance()
    qbit.hold(HELD_HASH, HELD, "/data/tv", CONTENTS)
    indexer = FakeIndexer()
    pool = Pool(transport=qbit.transport())
    worker = CrossSeed(store, None, pool, indexer, 5.0, sleep=_no_sleep)
    yield {
        "instance": instance,
        "trackers": trackers,
        "qbit": qbit,
        "indexer": indexer,
        "worker": worker,
        "store": store,
    }
    await pool.aclose()


async def _no_sleep(_: float) -> None:
    return None


async def start(world, *slugs: str, again: bool = False):
    store: Store = world["store"]
    settings = await store.cross_seed_settings()
    sources = await plan_sources(store, CrossSeedFilters(), settings.min_size_bytes)
    return await store.create_cross_seed_run(
        [world["trackers"][s] for s in slugs], CrossSeedFilters(), again, sources
    )


async def finish(world, ticks: int = 10) -> None:
    for _ in range(ticks):
        await world["worker"].tick()


async def test_a_proven_match_is_added_unchecked_and_others_wait(world) -> None:
    store, qbit, indexer = world["store"], world["qbit"], world["indexer"]
    proven = build_torrent("Show.S01", FILES, pieces=PIECES, tracker="hd")
    exact = build_torrent("Show.S01.FR", FILES, pieces=b"\x09" * 40, tracker="fr")
    other = build_torrent("Show.S01.FR.x", [("a.mkv", 4 * GIB + 4000)], tracker="fr")
    indexer.releases = [
        ("hd", "Show S01 HD", proven),
        ("fr", "Show S01", exact),
        ("fr", "Show S01 other", other),
    ]
    run = await start(world, "hd", "fr")
    delay = await world["worker"].tick()
    assert delay == 30, "the search delay, after a search"
    assert indexer.searches[0].query == "Show.S01"
    assert sorted(indexer.searches[0].trackers) == ["fr", "hd"]

    await finish(world)
    matches = {m.title: m for m in await store.cross_seed_matches()}
    assert matches["Show S01 HD"].state == "seeding"
    assert matches["Show S01"].state == "pending" and matches["Show S01"].kind == MATCH_EXACT
    assert matches["Show S01 other"].state == "no_match"
    added = qbit.added[0]
    assert added["skip_checking"] == "true" and added["stopped"] == "false"
    assert added["savepath"] == "/data/tv" and added["autoTMM"] == "false"
    assert added["contentLayout"] == "Original" and added["tags"] == "cross-seed"
    assert (await store.cross_seed_run(run.id)).state == "done"
    assert "PASSKEY" not in str(await store.cross_seed_matches()), "the .torrent is never served"


async def test_an_approved_exact_match_is_renamed_rechecked_then_started(world) -> None:
    store, qbit, indexer = world["store"], world["qbit"], world["indexer"]
    exact = build_torrent("Show.S01.FR", FILES, pieces=b"\x09" * 40, tracker="fr")
    qbit.contents[parse_meta(exact).infohash] = CONTENTS
    indexer.releases = [("fr", "Show S01", exact)]
    await start(world, "fr")
    await finish(world, 2)
    [match] = await store.cross_seed_matches(states=["pending"])
    assert await store.set_cross_seed_match(match.id, "approved", only_from=("pending",))
    await world["worker"].tick()
    added = qbit.added[0]
    assert added["stopped"] == "true" and "skip_checking" not in added
    renames = [form for path, form in qbit.calls if path == "torrents/renameFile"]
    assert renames[0] == {
        "hash": match.infohash,
        "oldPath": "Show.S01.FR/Show.S01E01.mkv",
        "newPath": "Show.S01/Show.S01E01.mkv",
    }
    assert (await store.cross_seed_match(match.id)).state == "checking"
    await finish(world, 3)
    done = await store.cross_seed_match(match.id)
    assert done.state == "seeding" and done.evidence["checked_progress"] == 1
    assert qbit.torrents[match.infohash].state == "uploading"


async def test_a_recheck_that_falls_short_removes_it_and_keeps_the_data(world) -> None:
    store, qbit, indexer = world["store"], world["qbit"], world["indexer"]
    lookalike = build_torrent("Show.S01", FILES, pieces=b"\x09" * 40, tracker="fr")
    # The same sizes, other bytes: a different encode.
    qbit.contents[parse_meta(lookalike).infohash] = ["x1", "x2", "nfo"]
    indexer.releases = [("fr", "Show S01", lookalike)]
    await start(world, "fr")
    await finish(world, 2)
    [match] = await store.cross_seed_matches(states=["pending"])
    await store.set_cross_seed_match(match.id, "approved")
    await finish(world, 4)
    failed = await store.cross_seed_match(match.id)
    assert failed.state == "failed" and "removed, data untouched" in failed.error
    assert match.infohash not in qbit.torrents
    assert qbit.disk["/data/tv/Show.S01/Show.S01E01.mkv"] == "e1"
    assert HELD_HASH in qbit.torrents


async def test_a_tracker_holding_the_content_is_not_searched(world) -> None:
    run = await start(world, "home")
    await finish(world, 2)
    assert not world["indexer"].searches
    [source] = await world["store"].run_sources(run.id)
    assert source["outcome"] == "skipped" and "already on every" in source["detail"]


async def test_a_content_searched_lately_waits_unless_asked(world) -> None:
    indexer = world["indexer"]
    await start(world, "hd")
    await finish(world, 2)
    await start(world, "hd")
    await finish(world, 2)
    assert len(indexer.searches) == 1, "within the re-search window"
    await start(world, "hd", again=True)
    await finish(world, 2)
    assert len(indexer.searches) == 2


async def test_a_release_compared_once_is_not_fetched_again(world) -> None:
    indexer = world["indexer"]
    indexer.releases = [("hd", "Show", build_torrent("Show", [("a", 4 * GIB + 4000)]))]
    await start(world, "hd")
    await finish(world, 2)
    await start(world, "hd", again=True)
    await finish(world, 2)
    assert indexer.downloads == ["g0"]


async def test_a_content_on_two_instances_is_one_source(world, store: Store) -> None:
    other = await store.create_instance(
        Instance(name="box2", base_url="http://box2.test", username="u", password="p")
    )
    await store.upsert_torrents(
        other.id,
        [
            Torrent(
                hash=HELD_HASH,
                name="Show.S01",
                size=4 * GIB + 4000,
                progress=1.0,
                save_path="/mnt/tv",
            )
        ],
    )
    sources = await plan_sources(store, CrossSeedFilters(), 0)
    assert len(sources) == 1
    only = await plan_sources(store, CrossSeedFilters(instances=[other.id]), 0)
    assert [s[1] for s in only] == [other.id]


async def test_a_paused_run_waits_and_a_cancelled_one_stops(world) -> None:
    store = world["store"]
    run = await start(world, "hd")
    await store.set_cross_seed_run_state(run.id, "paused")
    await finish(world, 2)
    assert not world["indexer"].searches
    with pytest.raises(InvalidError, match="already going"):
        await start(world, "fr")
    await store.set_cross_seed_run_state(run.id, "cancelled")
    assert await store.active_cross_seed_run() is None


async def test_settings_are_checked(store: Store) -> None:
    with pytest.raises(InvalidError, match="tag is needed"):
        await store.set_cross_seed_settings(CrossSeedSettings(label="both", tag=" "))
    with pytest.raises(InvalidError, match="label"):
        await store.set_cross_seed_settings(CrossSeedSettings(label="sticker"))
    saved = await store.set_cross_seed_settings(
        CrossSeedSettings(label="category", category="xseed", delay_s=5)
    )
    assert (saved.label, saved.category, saved.delay_s) == ("category", "xseed", 5)


async def test_a_category_label_is_created_and_sent(world) -> None:
    store, qbit, indexer = world["store"], world["qbit"], world["indexer"]
    await store.set_cross_seed_settings(CrossSeedSettings(label="category", category="xseed"))
    indexer.releases = [("hd", "Show", build_torrent("S", FILES, pieces=PIECES))]
    await start(world, "hd")
    await finish(world, 3)
    assert qbit.categories == {"xseed": ""}
    assert qbit.added[0]["category"] == "xseed" and "tags" not in qbit.added[0]


# ── Over HTTP ────────────────────────────────────────────────────────────


@pytest.fixture
async def api(world, store: Store):
    from datetime import datetime

    from tests.conftest import PASSWORD
    from tm import auth as tm_auth
    from tm.api import Deps, create_app
    from tm.config import Config
    from tm.sse import Hub

    cfg = Config()
    cfg.security.cookie_secure = False
    cfg.metrics.enabled = False
    manager = tm_auth.Manager(store, cfg.security)
    await manager.set_password("admin", PASSWORD)
    deps = Deps(
        store=store,
        auth=manager,
        hub=Hub(start_revision=store.revision),
        clients=Pool(),
        config=cfg,
        version="test",
        started=datetime.now(),
        crossseed=world["worker"],
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        yield c


async def test_a_run_over_http(api: httpx.AsyncClient, world) -> None:
    world["indexer"].releases = [
        ("fr", "Show S01", build_torrent("Show.S01.FR", FILES, pieces=b"\x09" * 40))
    ]
    overview = (await api.get("/api/v1/cross-seed")).json()
    assert [t["slug"] for t in overview["trackers"]] == ["fr", "hd", "home"]
    refused = await api.post("/api/v1/cross-seed/runs", json={"trackers": ["nope"]})
    assert refused.status_code == 422
    made = await api.post("/api/v1/cross-seed/runs", json={"trackers": ["fr"]})
    assert made.status_code == 201, made.text
    run = made.json()
    assert run["total"] == 1 and run["state"] == "running"
    paused = await api.post(f"/api/v1/cross-seed/runs/{run['id']}/pause")
    assert paused.json()["state"] == "paused"
    again = await api.post(f"/api/v1/cross-seed/runs/{run['id']}/pause")
    assert again.status_code == 422
    await api.post(f"/api/v1/cross-seed/runs/{run['id']}/resume")
    await finish(world, 2)

    pending = (await api.get("/api/v1/cross-seed/matches", params={"state": "pending"})).json()
    [match] = pending["items"]
    assert match["kind"] == "exact" and match["tracker"]["slug"] == "fr"
    assert "PASSKEY" not in str(pending)
    rejected = await api.post("/api/v1/cross-seed/matches/reject", json={"ids": [match["id"]]})
    assert rejected.json() == {"changed": [match["id"]], "unchanged": []}
    approved = await api.post("/api/v1/cross-seed/matches/approve", json={"ids": [match["id"]]})
    assert approved.json()["changed"] == [match["id"]], "a rejected match can be taken back"
    detail = (await api.get(f"/api/v1/cross-seed/runs/{run['id']}")).json()
    assert detail["sources"][0]["outcome"] == "searched"


async def test_settings_over_http(api: httpx.AsyncClient) -> None:
    settings = (await api.get("/api/v1/cross-seed/settings")).json()
    assert settings["auto_proven"] is True and settings["label"] == "tag"
    bad = await api.put("/api/v1/cross-seed/settings", json={**settings, "label": "x"})
    assert bad.status_code == 422
    saved = await api.put("/api/v1/cross-seed/settings", json={**settings, "delay_s": 60})
    assert saved.json()["delay_s"] == 60


# ── On the command line ──────────────────────────────────────────────────


def test_the_command_line(tmp_path) -> None:
    import asyncio

    from typer.testing import CliRunner

    from tm.cli import _register_subcommands, app

    _register_subcommands()
    runner = CliRunner()
    db = tmp_path / "tm.db"
    config = tmp_path / "config.yaml"
    config.write_text(f"database:\n  path: {db}\nlog:\n  level: error\n")

    def tm(*args: str):
        return runner.invoke(app, ["--config", str(config), *args])

    assert tm("migrate").exit_code == 0

    async def seed() -> None:
        async with await Store.open(str(db)) as store:
            await store.upsert_tracker(Tracker(slug="hd", name="HD", prowlarr_id=1))
            await store.upsert_tracker(Tracker(slug="manual", name="Manual"))

    asyncio.run(seed())
    refused = tm("cross-seed", "run", "-t", "manual")
    assert refused.exit_code != 0 and "Prowlarr can search" in refused.output
    made = tm("cross-seed", "run", "-t", "hd")
    assert made.exit_code == 0, made.output
    assert "run 1: 0 content(s)" in made.stdout
    assert tm("cross-seed", "pause").stdout.strip() == "run 1: paused"
    assert "run 1: paused" in tm("cross-seed", "status").stdout
    assert tm("cross-seed", "cancel").stdout.strip() == "run 1: cancelled"
    assert tm("cross-seed", "pause").exit_code != 0
    shown = tm("cross-seed", "settings", "--label", "both", "--delay", "45").stdout
    assert "label" in shown and "both" in shown and "45" in shown
    assert tm("cross-seed", "settings", "--label", "sticker").exit_code != 0
    assert "none" in tm("cross-seed", "approve", "99").stdout
