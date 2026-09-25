"""Import the sync-sharewood catalogue into the library.

sync-sharewood tracked ~117,000 Sharewood uploads while they were being
re-uploaded to Calewood, La Cale and Torr9. Its database is a catalogue of
releases — most of them not on your instances — with each one's category,
the infohashes of its uploads, links to where it was seen, and for a few
hundred of them, the descriptions and NFOs that were written for it.

This reads that database **read-only** and never touches anything else in the
checkout (its ``.envrc`` holds tracker credentials). It is safe to run again:
a release is found by its Sharewood id or by any of its infohashes, so a
second run fills gaps and changes nothing it already knew.

What maps to what:

- web_torrents row      → a release (origin ``sharewood``, legacy id = its id)
- its category          → one of your subcategories, by :data:`SUBCATEGORIES`;
                          one with no counterpart is created, never dropped
- sharewood / calewood /
  lacale hashes         → the release's infohashes, so a torrent you hold
                          joins its catalogue entry
- url_sharewood / _torr9
  / _lacale             → presence on those trackers, dated by the sync
- la-cale-pres/<id>/    → descriptions and the NFO; its lacale_title.txt
                          and .torrent
- torrents-lacale/<hash>.torrent → the files, so a re-upload of the same
                          files joins its release by layout
"""

from __future__ import annotations

import json
import multiprocessing
import os
import re
import sqlite3
from collections import Counter
from collections.abc import Callable, Iterator
from concurrent.futures import ProcessPoolExecutor
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from tm.content.keys import keys_from
from tm.library.parse import parse_many
from tm.models import Tracker
from tm.store import CatalogueItem, Store, slugify
from tm.torrentfile.meta import parse_meta

__all__ = ["SUBCATEGORIES", "ImportReport", "run"]

SOURCE = "sharewood"

#: Legacy category → your top-level category's slug, for a legacy
#: subcategory with no counterpart: it is created there.
TOP_LEVELS = {
    "Vidéos": "video",
    "Audios": "audios",
    "Ebooks": "ebooks",
    "Formations": "formations",
    "Jeux-Vidéos": "video-games",
    "Applications": "applications",
    "XXX": "xxx",
}

#: (legacy category, legacy subcategory) → your subcategory's path. A pair
#: not listed is created under TOP_LEVELS[category] with its legacy name.
SUBCATEGORIES: dict[tuple[str, str], str] = {
    ("Vidéos", "Films"): "video/movies",
    ("Vidéos", "Series"): "video/series",
    ("Vidéos", "Séries"): "video/series",
    ("Vidéos", "Emissions"): "video/tv-shows",
    ("Vidéos", "Documentaires"): "video/documentaries",
    ("Vidéos", "Spectacles"): "video/shows-and-concerts",
    ("Vidéos", "Sports"): "video/sports",
    ("Vidéos", "Videos Clips"): "video/videos-clips",
    ("Vidéos", "Karaoke Video"): "audios/karaoke",
    ("Vidéos", "Films X"): "xxx/movies",
    ("Audios", "Musiques"): "audios/musics",
    ("Audios", "Podcasts"): "audios/podcasts",
    ("Audios", "Samples"): "audios/samples",
    ("Audios", "Audiobooks"): "ebooks/audio-ebooks",
    ("Ebooks", "Ebooks"): "ebooks/books",
    ("Ebooks", "BDs"): "ebooks/bds",
    ("Ebooks", "Comics"): "ebooks/comics",
    ("Ebooks", "Mangas"): "ebooks/mangas",
    ("Ebooks", "Presse"): "ebooks/press",
    ("Ebooks", "Audiobooks"): "ebooks/audio-ebooks",
    ("Ebooks", "Ebooks X"): "xxx/ebooks",
    ("Formations", "Formations Video"): "formations/video-formations",
    ("Applications", "Windows"): "applications/applications-windows",
    ("Applications", "Mac"): "applications/applications-mac",
    ("Applications", "Linux"): "applications/applications-linux",
    ("Applications", "APK"): "applications/applications-smartphone-and-tablet",
    ("Jeux-Vidéos", "Windows"): "video-games/games-windows",
    ("Jeux-Vidéos", "Linux"): "video-games/games-linux",
    ("Jeux-Vidéos", "APK"): "video-games/games-smartphone-and-tablet",
    ("Jeux-Vidéos", "Retro"): "video-games/retrogaming-and-emulation",
    ("Jeux-Vidéos", "Sony"): "video-games/sony-ps1",
    ("Jeux-Vidéos", "Microsoft"): "video-games/xbox-360",
    ("Jeux-Vidéos", "Nintendo"): "video-games/wii",
    ("XXX", "Films X"): "xxx/movies",
    ("XXX", "Ebooks X"): "xxx/ebooks",
    ("XXX", "Hentai"): "xxx/hentai",
    ("XXX", "ImagesX"): "xxx/images",
    ("XXX", "BDs"): "xxx/ebooks",
}

#: The kind of a subcategory the import creates, where "generic" would lose
#: structure the names have.
CREATED_KINDS = {"Animes": "series", "Films Animations": "movie"}

#: The trackers a row links to: raw_json field → (slug, name, host).
TRACKERS = {
    "url_sharewood": ("sharewood", "Sharewood", "www.sharewood.tv"),
    "url_torr9": ("torr9", "Torr9", "torr9.net"),
    "url_lacale": ("la-cale", "La Cale", "la-cale.space"),
}

#: raw_json field → how the release_hashes row records where it came from.
#: content_hash is deliberately absent: it is never one of the row's
#: infohashes and never matches a torrent — Calewood's own fingerprint.
HASH_FIELDS = {"sharewood_hash": "sharewood", "calewood_hash": "calewood", "lacale_hash": "lacale"}

#: la-cale-pres file → release_texts kind, first existing file wins.
TEXT_FILES = {
    "sharewood": ("sharewood.txt",),
    "lacale": ("lacale.txt",),
    "nfo": ("sharewood.nfo", "sharewood.original.nfo"),
}

_INFOHASH = re.compile(r"^[0-9a-f]{40}$")
#: lacale_tmdb_type → TMDB's own type. MUSIC ids are MusicBrainz UUIDs and
#: XXX ids are another database's, so neither is carried over.
TMDB_TYPES = {"MOVIE": "movie", "TV": "tv"}
BATCH = 2000


@dataclass(slots=True)
class ImportReport:
    rows: int = 0
    skipped: int = 0
    created: int = 0
    updated: int = 0
    joined: int = 0
    merged: int = 0
    texts: int = 0
    torrents: int = 0
    # Description folders whose catalogue row is gone, attached to a release
    # by their .torrent files instead — and those that matched nothing.
    orphans_attached: int = 0
    orphans_unmatched: list[str] = field(default_factory=list)
    filed: int = 0
    works_created: int = 0
    # Works given the TMDB id the catalogue knew, so the lookup is one
    # request rather than a search.
    tmdb_seeded: int = 0
    # Subcategories created because a legacy one had no counterpart.
    subcategories_created: list[str] = field(default_factory=list)
    # Where each legacy (category, subcategory) goes, with its row count.
    plan: list[tuple[str, str, str, int]] = field(default_factory=list)


def _read_text(path: Path) -> str:
    data = path.read_bytes()
    try:
        return data.decode("utf-8")
    except UnicodeDecodeError:
        # NFOs are traditionally code page 437 — box-drawing characters.
        return data.decode("cp437")


def _torrent_facts(path: Path) -> tuple[str, int, str] | None:
    """(layout key, file count, infohash) from a .torrent, or None."""
    try:
        meta = parse_meta(path.read_bytes())
    except Exception:
        return None
    keys = keys_from(meta)
    # The scan's own count, which leaves out padding files, so a catalogue
    # release and the held one it matches report the same number.
    return keys.layout, keys.file_count, meta.infohash


def _folder_texts(folder: Path) -> dict[str, str]:
    texts: dict[str, str] = {}
    for kind, candidates in TEXT_FILES.items():
        for candidate in candidates:
            if (folder / candidate).is_file():
                texts[kind] = _read_text(folder / candidate)
                break
    return texts


async def _attach_orphan(store: Store, folder: Path, report: ImportReport) -> None:
    """A folder whose catalogue row is gone (the row left Calewood's list,
    say) still has its descriptions and its .torrent files: attach them to
    the release those name."""
    texts = _folder_texts(folder)
    if not texts:
        return
    hashes: list[tuple[str, str]] = []
    layout_key = ""
    for name, where in (("lacale.torrent", "lacale"), ("sharewood.torrent", "sharewood")):
        facts = _torrent_facts(folder / name) if (folder / name).is_file() else None
        if facts is None:
            continue
        layout_key = layout_key or facts[0]
        if _INFOHASH.match(facts[2]):
            hashes.append((facts[2], where))
    if await store.attach_texts(hashes, layout_key, texts) is None:
        report.orphans_unmatched.append(folder.name)
    else:
        report.orphans_attached += 1
        report.texts += len(texts)


def _rows(db: sqlite3.Connection) -> Iterator[tuple[int, str, str, str, float, dict[str, Any]]]:
    for rid, name, category, subcategory, synced, raw in db.execute(
        """SELECT CAST(id AS INTEGER), name, COALESCE(category, ''), COALESCE(subcategory, ''),
                  synced_at, raw_json
           FROM web_torrents ORDER BY CAST(id AS INTEGER)"""
    ):
        yield rid, name, category, subcategory, synced, json.loads(raw)


def _parse_chunk(args: tuple[list[tuple[str, str]], str]) -> list[Any]:
    """Run in a worker process: guessit is pure Python and holds the GIL,
    so threads would not help."""
    names, kind = args
    return parse_many(names, kind)


async def run(
    store: Store,
    root: Path,
    *,
    dry_run: bool = False,
    progress: Callable[[str], None] = lambda _: None,
    workers: int | None = None,
) -> ImportReport:
    """Import the catalogue under ``root`` (the sync-sharewood checkout)."""
    report = ImportReport()
    db_path = root / "webserver.sqlite3"
    if not db_path.is_file():
        raise FileNotFoundError(f"no webserver.sqlite3 under {root}")
    # Read-only, and immutable so SQLite takes no lock on a file another
    # process may still have open.
    db = sqlite3.connect(f"file:{db_path}?mode=ro&immutable=1", uri=True)
    try:
        return await _run(store, root, db, report, dry_run, progress, workers)
    finally:
        db.close()


async def _run(
    store: Store,
    root: Path,
    db: sqlite3.Connection,
    report: ImportReport,
    dry_run: bool,
    progress: Callable[[str], None],
    workers: int | None,
) -> ImportReport:
    # ── Where every legacy category goes ─────────────────────────────────
    pairs = Counter(
        (row[0] or "", row[1] or "")
        for row in db.execute("SELECT category, subcategory FROM web_torrents")
    )
    tree = await store.category_tree()
    paths = {c.path: c for top in tree for c in [top, *top.children]}
    target_of: dict[tuple[str, str], str] = {}
    to_create: dict[str, tuple[str, str, str]] = {}  # path → (top slug, name, kind)
    for (category, subcategory), count in sorted(pairs.items()):
        path = SUBCATEGORIES.get((category, subcategory))
        top = TOP_LEVELS.get(category)
        if path is None and top is not None and subcategory:
            existing = next(
                (
                    c
                    for c in paths.values()
                    if c.parent
                    and c.path.startswith(f"{top}/")
                    and c.name.lower() == subcategory.lower()
                ),
                None,
            )
            if existing is not None:
                path = existing.path
            else:
                path = f"{top}/{slugify(subcategory)}"
                to_create[path] = (top, subcategory, CREATED_KINDS.get(subcategory, "generic"))
        if path is None:
            report.plan.append((category, subcategory, "(skipped)", count))
            continue
        target_of[(category, subcategory)] = path
        report.plan.append((category, subcategory, path, count))
    if dry_run:
        report.subcategories_created = sorted(to_create)
        report.rows = sum(pairs.values())
        report.skipped = sum(n for c, s, p, n in report.plan if p == "(skipped)")
        return report

    for path, (top, name, kind) in sorted(to_create.items()):
        parent = paths.get(top)
        if parent is None:
            continue
        created = await store.create_category(name, parent=parent.id, kind=kind)
        # Under the planned path too: that is what target_of refers to.
        paths[created.path] = paths[path] = created
        report.subcategories_created.append(created.path)
        progress(f"created subcategory {created.path} ({kind})")
    sub_of = {pair: paths[path].id for pair, path in target_of.items() if path in paths}
    kind_of = {paths[p].id: paths[p].kind for p in target_of.values() if p in paths}

    # ── The trackers it links to ─────────────────────────────────────────
    tracker_ids: dict[str, int] = {}
    for fieldname, (slug, name, host) in TRACKERS.items():
        tracker_id = await store.tracker_for_host(host)
        if tracker_id is None:
            tracker_id = await store.upsert_tracker(Tracker(slug=slug, name=name))
            await store.add_tracker_host(tracker_id, host)
            progress(f"added tracker {name} ({host})")
        tracker_ids[fieldname] = tracker_id

    # ── The rows ─────────────────────────────────────────────────────────
    pres = root / "la-cale-pres"
    torrents = root / "torrents-lacale"
    placement: dict[int, list[int]] = {}  # subcategory id → release ids
    batch: list[CatalogueItem] = []
    batch_subs: dict[int, int] = {}
    batch_tmdb: dict[int, tuple[int, str]] = {}
    release_tmdb: dict[int, tuple[int, str]] = {}  # release id → (tmdb id, type)

    async def flush() -> None:
        ids, counts = await store.import_catalogue(batch, SOURCE)
        report.created += counts.created
        report.updated += counts.updated
        report.joined += counts.joined
        report.merged += counts.merged
        for legacy_id, sub in batch_subs.items():
            placement.setdefault(sub, []).append(ids[legacy_id])
        for legacy_id, tmdb in batch_tmdb.items():
            release_tmdb[ids[legacy_id]] = tmdb
        batch.clear()
        batch_subs.clear()
        batch_tmdb.clear()
        progress(
            f"read {report.rows} rows: {report.created} new, {report.joined} joined a held torrent"
        )

    for legacy_id, name, category, subcategory, synced, raw in _rows(db):
        report.rows += 1
        sub = sub_of.get((category, subcategory))
        if sub is None:
            report.skipped += 1
            continue
        item = CatalogueItem(
            legacy_id=legacy_id,
            name=name,
            size=int(raw.get("size_bytes") or 0),
            title_hint=str(raw.get("lacale_title") or ""),
            synced_at=int(synced or 0),
        )
        for fieldname, where in HASH_FIELDS.items():
            value = str(raw.get(fieldname) or "").lower()
            if _INFOHASH.match(value):
                item.hashes.append((value, where))
        for fieldname, tracker_id in tracker_ids.items():
            url = str(raw.get(fieldname) or "")
            if url.startswith("http"):
                item.presence.append((tracker_id, url))

        folder = pres / str(legacy_id)
        if folder.is_dir():
            item.texts = _folder_texts(folder)
            report.texts += len(item.texts)
            if (folder / "lacale_title.txt").is_file():
                # Edited by hand after the row was synced: the better hint.
                item.title_hint = _read_text(folder / "lacale_title.txt").strip() or item.title_hint
        lacale = str(raw.get("lacale_hash") or "").lower()
        for torrent_file in (folder / "lacale.torrent", torrents / f"{lacale}.torrent"):
            if lacale and torrent_file.is_file():
                facts = _torrent_facts(torrent_file)
                if facts is not None:
                    item.layout_key, item.file_count, infohash = facts
                    if _INFOHASH.match(infohash) and infohash not in {h for h, _ in item.hashes}:
                        item.hashes.append((infohash, "lacale"))
                    report.torrents += 1
                    break

        tmdb_type = TMDB_TYPES.get(str(raw.get("lacale_tmdb_type") or "").upper())
        tmdb_id = str(raw.get("lacale_tmdb_id") or "")
        if tmdb_type and tmdb_id.isdigit():
            batch_tmdb[legacy_id] = (int(tmdb_id), tmdb_type)

        batch.append(item)
        batch_subs[legacy_id] = sub
        if len(batch) >= BATCH:
            await flush()
    if batch:
        await flush()

    # ── Description folders with no catalogue row ────────────────────────
    known = {row[0] for row in db.execute("SELECT CAST(id AS INTEGER) FROM web_torrents")}
    if pres.is_dir():
        for folder in sorted(pres.iterdir()):
            if not folder.is_dir() or not folder.name.isdigit() or int(folder.name) in known:
                continue
            await _attach_orphan(store, folder, report)
        if report.orphans_attached or report.orphans_unmatched:
            progress(
                f"{report.orphans_attached} description folders with no catalogue row "
                f"attached by their .torrent, {len(report.orphans_unmatched)} matched nothing"
            )

    # ── Filing, parsing on every core ────────────────────────────────────
    total = sum(len(v) for v in placement.values())
    progress(f"filing {total} releases")
    # spawn, not fork: this process runs aiosqlite's threads, and forking a
    # threaded process can leave a child holding a lock no thread will free.
    with ProcessPoolExecutor(
        max_workers=workers or os.cpu_count() or 2, mp_context=multiprocessing.get_context("spawn")
    ) as pool:
        for sub, release_ids in sorted(placement.items()):
            rows = []
            for start in range(0, len(release_ids), 900):
                chunk = release_ids[start : start + 900]
                rows += await store.fetch_all(
                    f"""SELECT id, name, title_hint FROM releases
                        WHERE id IN ({",".join("?" * len(chunk))})
                          AND placed_by IN ('', 'qbit')""",
                    chunk,
                )
            if not rows:
                continue
            kind = kind_of[sub]
            chunks = [rows[i : i + 500] for i in range(0, len(rows), 500)]
            parsed_chunks = pool.map(
                _parse_chunk, [([(r[1], r[2]) for r in c], kind) for c in chunks]
            )
            items = [
                (row[0], where)
                for chunk, parsed in zip(chunks, parsed_chunks, strict=True)
                for row, where in zip(chunk, parsed, strict=True)
            ]
            filed = await store.file_parsed(sub, kind, items, placed_by="legacy")
            report.filed += filed.assigned
            report.works_created += filed.works_created
            progress(f"filed {report.filed} of {total}")

    report.tmdb_seeded = await store.seed_tmdb(release_tmdb)
    # Releases the catalogue gave a layout to may now match held ones.
    await store.sync_held_releases()
    return report
