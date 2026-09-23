"""``tm demo seed``: a throwaway database with plausible data in it.

Useful for looking at the UI before any real instance exists, and for
exercising the views that only mean something with history behind them.
Nothing here talks to a real instance.
"""

from __future__ import annotations

import random
import time
from typing import Annotated

import typer

from tm.cli import app
from tm.cli.common import confirm, open_store, run, state_of
from tm.content import layout_key, loose_key, piece_digest
from tm.models import (
    CONTENT_OK,
    AuditEntry,
    Category,
    Content,
    Instance,
    Policy,
    Torrent,
    TorrentRef,
    TorrentTracker,
    Tracker,
)
from tm.store import RollupPoint, Store

demo_app = typer.Typer(help="Fill a throwaway database with fake data.", no_args_is_help=True)
app.add_typer(demo_app, name="demo")

GIB = 1024**3

TRACKERS = [
    ("example-hd", "Example HD", "tracker.example-hd.test"),
    ("example-flac", "Example FLAC", "announce.example-flac.test"),
    ("example-general", "Example General", "tracker.example-general.test"),
]

RELEASE_NAMES = [
    "Some.Film.2024.2160p.UHD.BluRay.REMUX-GRP",
    "Another.Film.2023.1080p.BluRay.x264-GRP",
    "A.Series.S03.1080p.WEB-DL.DDP5.1-GRP",
    "Documentary.Series.S01.2160p.WEB-DL-GRP",
    "An.Album.2024.24bit.FLAC",
    "Another.Album.1997.FLAC",
    "Old.Film.1962.1080p.BluRay.FLAC-GRP",
    "Concert.2019.2160p.WEB-DL-GRP",
]

STATES = ["uploading", "stalledUP", "downloading", "pausedUP", "checkingUP", "error"]
CATEGORIES = ["films", "tv", "music", "docs", ""]
TAGS = [["keep"], ["keep", "hd"], ["hnr"], [], ["archive"]]

#: Hours of hourly rollup history to invent.
BACKFILL_HOURS = 72


def random_hash(rng: random.Random) -> str:
    return "".join(rng.choice("0123456789abcdef") for _ in range(40))


def demo_categories() -> list[Category]:
    """A plausible tracker taxonomy: native ids under the normalised
    Newznab groups, the shape Prowlarr reports."""
    groups = [
        (2000, "Movies", ["Movies/HD", "Movies/UHD", "Movies/Remux"]),
        (5000, "TV", ["TV/HD", "TV/UHD"]),
        (3000, "Audio", ["Audio/Lossless", "Audio/MP3"]),
    ]
    out: list[Category] = []
    for newznab, name, subs in groups:
        out.append(Category(id=newznab, newznab=newznab, name=name))
        for index, sub in enumerate(subs, start=1):
            out.append(Category(id=newznab + index, newznab=newznab, name=sub, parent=newznab))
    return out


@demo_app.command("seed")
def seed(
    ctx: typer.Context,
    instances: Annotated[int, typer.Option("--instances")] = 3,
    torrents: Annotated[int, typer.Option("--torrents", help="per instance")] = 40,
    seed_value: Annotated[int, typer.Option("--seed", help="for reproducible data")] = 1,
) -> None:
    """Populate the database with fake instances, trackers and torrents.

    It writes to whatever `database.path` points at, so point it somewhere
    throwaway.
    """
    state = state_of(ctx)
    confirm(
        state,
        f"Write demo data into {state.cfg.database.path}? Use a throwaway database.",
    )

    async def body() -> None:
        rng = random.Random(seed_value)
        async with open_store(state.cfg) as store:
            tracker_ids = await _seed_trackers(store)
            created = await _seed_instances(store, instances)
            totals = await _seed_torrents(store, rng, created, torrents, tracker_ids)
            await _seed_content_groups(store, rng, created, tracker_ids)
            await _backfill_rollups(store, rng, created, totals)
            await _seed_audit(store, rng, created)
        typer.echo(
            f"seeded {len(created)} instance(s), {len(TRACKERS)} tracker(s), "
            f"{sum(t['torrents'] for t in totals.values())} torrent(s)"
        )
        typer.echo("run `tm serve` and open the UI to look around")

    run(body)


async def _seed_trackers(store: Store) -> dict[str, int]:
    ids: dict[str, int] = {}
    categories = demo_categories()
    for index, (slug, name, host) in enumerate(TRACKERS):
        tracker_id = await store.upsert_tracker(
            Tracker(slug=slug, name=name, site_url=f"https://{host}")
        )
        await store.add_tracker_host(tracker_id, host)
        await store.replace_categories(tracker_id, categories)
        # Only some trackers declare a policy, which is the realistic case
        # and also what makes the "missing from" denominator interesting.
        if index < 2:
            await store.set_policy(
                tracker_id,
                Policy(min_ratio=1.0, min_seed_time=259200, hnr_window=2592000),
            )
        ids[slug] = tracker_id
    return ids


async def _seed_instances(store: Store, count: int) -> list[Instance]:
    names = ["seedbox-nl", "seedbox-de", "home", "archive", "spare"]
    out: list[Instance] = []
    for index in range(count):
        name = names[index % len(names)]
        created = await store.create_instance(
            Instance(
                name=name if index < len(names) else f"{name}-{index}",
                base_url=f"http://{name}.example:8080",
                username="demo",
                password="demo",
            )
        )
        await store.set_instance_status(created.id, "ok", "", "2.11.2", "v5.0.0")
        out.append(created)
    return out


async def _seed_torrents(
    store: Store,
    rng: random.Random,
    instances: list[Instance],
    per_instance: int,
    tracker_ids: dict[str, int],
) -> dict[int, dict[str, int]]:
    now = int(time.time())
    totals: dict[int, dict[str, int]] = {}

    for instance in instances:
        rows: list[Torrent] = []
        for index in range(per_instance):
            name = RELEASE_NAMES[(index * 7 + instance.id) % len(RELEASE_NAMES)]
            size = rng.randint(1, 60) * GIB
            downloaded = size
            uploaded = int(size * rng.uniform(0.0, 3.0))
            rows.append(
                Torrent(
                    hash=random_hash(rng),
                    name=f"{name}.part{index:02d}",
                    size=size,
                    progress=1.0,
                    state=rng.choice(STATES),
                    downloaded=downloaded,
                    uploaded=uploaded,
                    ratio=uploaded / downloaded if downloaded else 0.0,
                    up_speed=rng.randint(0, 8) * 1024 * 1024,
                    dl_speed=0,
                    added_on=now - rng.randint(3600, 90 * 86400),
                    completion_on=now - rng.randint(0, 3600),
                    seeding_time=rng.randint(0, 40 * 86400),
                    category=rng.choice(CATEGORIES),
                    tags=rng.choice(TAGS),
                    save_path=f"/data/{rng.choice(['films', 'tv', 'music'])}",
                )
            )
        await store.upsert_torrents(instance.id, rows)

        # Attribute most of them, leaving a few unattributed so the
        # "unassigned hosts" prompt has something to show.
        for row in rows[: int(len(rows) * 0.9)]:
            _, _, host = TRACKERS[rng.randrange(len(TRACKERS))]
            await store.set_torrent_trackers(
                TorrentRef(instance=instance.id, hash=row.hash),
                [TorrentTracker(url=f"https://{host}/PASSKEY/announce", host=host, status=2)],
            )
        totals[instance.id] = {
            "torrents": len(rows),
            "size": sum(r.size for r in rows),
            "uploaded": sum(r.uploaded for r in rows),
            "downloaded": sum(r.downloaded for r in rows),
        }
    _ = tracker_ids
    return totals


async def _seed_content_groups(
    store: Store, rng: random.Random, instances: list[Instance], tracker_ids: dict[str, int]
) -> None:
    """Three deliberate groups, one per interesting case.

    A verified cross-seed, a same-layout pair that cannot be *proven*
    identical because the piece lengths differ, and a near miss with an
    extra file — which is exactly the difference that gets an upload
    rejected.
    """
    if len(instances) < 2:
        return

    from tm.torrentfile import File

    def identify(infohash: str, files: list[File], piece_length: int, name: str) -> Content:
        size = sum(f.length for f in files)
        return Content(
            infohash=infohash,
            status=CONTENT_OK,
            algo=1,
            layout_key=layout_key(files),
            loose_key=loose_key(size, len(files)),
            piece_digest=piece_digest(piece_length, bytes(range(20)) * 4),
            piece_length=piece_length,
            file_count=len(files),
            content_size=size,
            private=True,
            base_name=name,
            scanned_at=int(time.time()),
        )

    cases = [
        # Same layout, same piece length: provably byte-identical.
        (
            "Verified.Release.2024.2160p.REMUX-GRP",
            [File(path=["V"], length=24 * GIB)],
            [16384, 16384],
        ),
        # Same layout, different piece length: unverified, never "different".
        ("Unverified.Release.2024.1080p-GRP", [File(path=["U"], length=12 * GIB)], [16384, 32768]),
    ]
    for name, files, piece_lengths in cases:
        for index, piece_length in enumerate(piece_lengths):
            instance = instances[index % len(instances)]
            infohash = random_hash(rng)
            await store.upsert_torrents(
                instance.id,
                [
                    Torrent(
                        hash=infohash,
                        name=name,
                        size=sum(f.length for f in files),
                        progress=1.0,
                        state="uploading",
                        uploaded=sum(f.length for f in files),
                        downloaded=sum(f.length for f in files),
                        ratio=1.0,
                        added_on=int(time.time()) - 5 * 86400,
                        save_path="/data/films",
                    )
                ],
            )
            await store.save_content(identify(infohash, files, piece_length, name))
            # Attribute each copy to a different tracker, so the group shows
            # which trackers hold it and which are missing it.
            _, _, host = TRACKERS[index % len(TRACKERS)]
            await store.set_torrent_trackers(
                TorrentRef(instance=instance.id, hash=infohash),
                [TorrentTracker(url=f"https://{host}/PASSKEY/announce", host=host, status=2)],
            )

    # A near miss: the same shape, one extra file.
    near = [File(path=["V"], length=24 * GIB), File(path=["V", "extra.nfo"], length=4096)]
    infohash = random_hash(rng)
    await store.upsert_torrents(
        instances[0].id,
        [
            Torrent(
                hash=infohash,
                name="Verified.Release.2024.2160p.REMUX-GRP.PROPER",
                size=sum(f.length for f in near),
                progress=1.0,
                state="uploading",
                added_on=int(time.time()) - 4 * 86400,
                save_path="/data/films",
            )
        ],
    )
    identity = identify(infohash, near, 16384, "Verified.Release.PROPER")
    # Force the loose key to match the verified group's, which is what makes
    # it show up as "related, not identical" rather than as its own group.
    identity.loose_key = loose_key(24 * GIB, 1)
    await store.save_content(identity)
    _ = tracker_ids


async def _backfill_rollups(
    store: Store,
    rng: random.Random,
    instances: list[Instance],
    totals: dict[int, dict[str, int]],
) -> None:
    """Invent 72 hours of hourly history for the dashboard's charts.

    The shape is drawn first and then scaled so the hours sum to *at most*
    the real lifetime total, with the last hour landing exactly on it. The
    obvious way round — accumulating forwards from zero — makes the series
    end above the real figure, and the chart then shows a spike of whatever
    the difference happens to be.
    """
    now_hour = (int(time.time()) // 3600) * 3600

    for instance in instances:
        total = totals.get(instance.id)
        if total is None:
            continue

        shape: list[float] = []
        for hour_index in range(BACKFILL_HOURS + 1):
            hour = now_hour - (BACKFILL_HOURS - hour_index) * 3600
            local = time.localtime(hour).tm_hour
            if local >= 19 or local <= 1:
                busy = 3.0  # evening
            elif 2 <= local <= 7:
                busy = 0.25  # overnight
            else:
                busy = 1.0
            shape.append(busy * rng.randint(1, 6))
        magnitude = sum(shape)

        # Two thirds of the lifetime total accrued in the window; the rest
        # predates it, which is what a real instance looks like.
        window = total["uploaded"] * 2 / 3
        cumulative = total["uploaded"] - int(window)

        for hour_index, weight in enumerate(shape):
            hour = now_hour - (BACKFILL_HOURS - hour_index) * 3600
            if magnitude > 0:
                cumulative += int(window * weight / magnitude)
            if hour_index == len(shape) - 1:
                cumulative = total["uploaded"]  # land exactly on the real figure
            await store.write_rollup_at(
                "instance",
                instance.id,
                hour,
                RollupPoint(
                    hour=hour,
                    scope_id=instance.id,
                    torrents=total["torrents"],
                    size=total["size"],
                    uploaded=cumulative,
                    downloaded=total["downloaded"],
                ),
            )


async def _seed_audit(store: Store, rng: random.Random, instances: list[Instance]) -> None:
    """A few audit rows so the activity panel is not empty."""
    now = int(time.time())
    actions = ["start", "stop", "recheck", "set_category", "add_tags", "delete"]
    for index in range(12):
        instance = instances[index % len(instances)]
        await store.write_audit(
            AuditEntry(
                at=now - rng.randint(60, 7 * 86400),
                actor=rng.choice(["ui", "cli"]),
                action=actions[index % len(actions)],
                instance=instance.id,
                targets=[TorrentRef(instance=instance.id, hash=random_hash(rng))],
                outcome="ok" if index % 5 else "error",
                detail="" if index % 5 else "instance refused the request",
                duration_ms=rng.randint(20, 900),
            )
        )
