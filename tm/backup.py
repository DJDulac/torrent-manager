"""Backing up and restoring: the database, and the files tm keeps beside it.

A backup is one ``.tar.gz``:

    tm-backup-20260925-143000/
      manifest.json     what is inside, and the database's checksum
      tm.db             a consistent snapshot, not a copy of the live file
      posters/…         the TMDB poster cache, when there is one
      tm.db.key         only with include_key — see below

The database is snapshotted with SQLite's online backup, so it is consistent
while `tm serve` is running and writing: copying the file would miss whatever
sits in the WAL, and could catch a page half-written.

**The encryption key is left out by default.** It is what keeps the instance
passwords, the Prowlarr and TMDB keys and the tracker announce URLs in the
database unreadable; an archive holding both is as good as holding them in
the clear. Keep the key somewhere else. ``include_key`` is for moving a whole
setup to another machine, and the archive is then a secret itself.

Restoring checks the manifest and the database's checksum before it touches
anything, refuses to replace an existing database unless told to, and only
ever writes the files the manifest names.
"""

from __future__ import annotations

import hashlib
import io
import json
import os
import shutil
import sqlite3
import tarfile
import tempfile
import time
from collections.abc import Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from tm import __version__

__all__ = [
    "FORMAT",
    "BackupError",
    "BackupReport",
    "RestoreReport",
    "backup",
    "key_path",
    "restore",
]

#: Bumped when the layout changes; restore refuses a format it does not know.
FORMAT = 1
MANIFEST = "manifest.json"
DATABASE = "tm.db"
KEY = "tm.db.key"
POSTERS = "posters"


class BackupError(Exception):
    """A backup that cannot be made, or an archive that cannot be restored."""


@dataclass(slots=True)
class BackupReport:
    path: Path
    size: int
    schema_version: int
    posters: int
    includes_key: bool


@dataclass(slots=True)
class RestoreReport:
    database: Path
    posters: int
    key_restored: bool
    manifest: dict[str, Any] = field(default_factory=dict)


def key_path(db_path: str, key_file: str = "") -> Path:
    """The key file a database uses: the configured one, or the one generated
    beside it. Never creates it — a backup must not mint a new key."""
    return Path(key_file) if key_file else Path(db_path + ".key")


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def _snapshot(db_path: Path, into: Path) -> int:
    """A consistent copy through SQLite's online backup; returns the schema
    version. Checked before it is archived: a backup nobody can open is worse
    than none, because it is trusted."""
    source = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    try:
        target = sqlite3.connect(into)
        try:
            source.backup(target)
            ok = target.execute("PRAGMA quick_check").fetchone()[0]
            if ok != "ok":
                raise BackupError(f"the snapshot failed its integrity check: {ok}")
            row = target.execute("SELECT MAX(version) FROM schema_version").fetchone()
            # A database in WAL mode stays in WAL mode; the snapshot is one
            # self-contained file.
            target.execute("PRAGMA journal_mode = DELETE")
        finally:
            target.close()
    finally:
        source.close()
    return int(row[0] or 0) if row else 0


def _poster_files(directory: Path) -> Iterator[Path]:
    if directory.is_dir():
        # Only finished files: a download in progress is written beside and
        # renamed, so a .part is never a poster.
        yield from sorted(p for p in directory.rglob("*") if p.is_file() and p.suffix != ".part")


def backup(
    db_path: str,
    output: Path,
    *,
    posters: Path | None = None,
    key_file: Path | None = None,
    include_key: bool = False,
) -> BackupReport:
    """Write a backup archive to ``output``."""
    database = Path(db_path)
    if not database.is_file():
        raise BackupError(f"no database at {database}")
    if output.exists():
        raise BackupError(f"{output} already exists; choose another name")
    if include_key and (key_file is None or not key_file.is_file()):
        raise BackupError(
            "no key file to include: the key is set inline in the config, or has not been "
            "generated yet"
        )

    stamp = time.strftime("%Y%m%d-%H%M%S")
    top = f"tm-backup-{stamp}"
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output.parent, prefix=".tm-backup-") as work:
        snapshot = Path(work) / DATABASE
        schema = _snapshot(database, snapshot)
        poster_files = list(_poster_files(posters)) if posters else []

        manifest = {
            "format": FORMAT,
            "created_at": int(time.time()),
            "tm_version": __version__,
            "schema_version": schema,
            "database": {
                "name": DATABASE,
                "sha256": _sha256(snapshot),
                "size": snapshot.stat().st_size,
            },
            "posters": len(poster_files),
            "includes_key": include_key,
        }
        # Written beside and renamed: an interrupted backup leaves no archive
        # rather than a truncated one that looks complete.
        partial = output.with_name(output.name + ".part")
        try:
            with tarfile.open(partial, "w:gz") as tar:
                data = json.dumps(manifest, indent=2).encode()
                info = tarfile.TarInfo(f"{top}/{MANIFEST}")
                info.size, info.mtime, info.mode = len(data), int(time.time()), 0o644
                tar.addfile(info, io.BytesIO(data))
                tar.add(snapshot, arcname=f"{top}/{DATABASE}", recursive=False)
                for poster in poster_files:
                    assert posters is not None
                    relative = poster.relative_to(posters).as_posix()
                    tar.add(poster, arcname=f"{top}/{POSTERS}/{relative}", recursive=False)
                if include_key and key_file is not None:
                    tar.add(key_file, arcname=f"{top}/{KEY}", recursive=False)
            # The archive may hold the key, and always holds encrypted
            # credentials: owner-only, like the key file itself.
            os.chmod(partial, 0o600)
            partial.replace(output)
        except BaseException:
            partial.unlink(missing_ok=True)
            raise
    return BackupReport(
        path=output,
        size=output.stat().st_size,
        schema_version=schema,
        posters=len(poster_files),
        includes_key=include_key,
    )


def _members(tar: tarfile.TarFile) -> tuple[str, dict[str, tarfile.TarInfo]]:
    """The archive's top directory and its members by path within it,
    refusing anything that is not a plain file or directory in one top
    directory — the layout backup() writes, and nothing else."""
    tops: set[str] = set()
    members: dict[str, tarfile.TarInfo] = {}
    for member in tar.getmembers():
        parts = Path(member.name).parts
        if member.name.startswith("/") or ".." in parts or len(parts) < 2:
            raise BackupError(f"unexpected entry in the archive: {member.name!r}")
        if not (member.isfile() or member.isdir()):
            raise BackupError(f"unexpected entry in the archive: {member.name!r} is not a file")
        tops.add(parts[0])
        members["/".join(parts[1:])] = member
    if len(tops) != 1:
        raise BackupError("not a tm backup: expected one top-level directory")
    return tops.pop(), members


def restore(
    archive: Path,
    db_path: str,
    *,
    posters: Path | None = None,
    key_file: Path | None = None,
    force: bool = False,
) -> RestoreReport:
    """Put a backup back. Checks everything before writing anything."""
    database = Path(db_path)
    if database.exists() and not force:
        raise BackupError(
            f"{database} already exists; stop `tm serve` and pass --force to replace it"
        )
    # Restoring onto a fresh machine is the point of a backup, so the
    # directory may not exist yet. Files are staged beside the target, so
    # putting them in place is a rename on one filesystem, not a copy.
    database.parent.mkdir(parents=True, exist_ok=True)
    try:
        # Closed by the `with tar` below; opened here so a file that is not a
        # gzipped tar is reported as such rather than as a traceback.
        tar = tarfile.open(archive, "r:gz")  # noqa: SIM115
    except (OSError, tarfile.TarError) as err:
        raise BackupError(f"cannot read {archive}: {err}") from err
    with tar, tempfile.TemporaryDirectory(dir=database.parent, prefix=".tm-restore-") as work:
        top, members = _members(tar)
        if MANIFEST not in members or DATABASE not in members:
            raise BackupError("not a tm backup: no manifest or no database")
        handle = tar.extractfile(members[MANIFEST])
        if handle is None:
            raise BackupError("not a tm backup: unreadable manifest")
        manifest = json.loads(handle.read())
        if manifest.get("format") != FORMAT:
            raise BackupError(f"backup format {manifest.get('format')!r} is not one this tm reads")

        # Only what the manifest describes: the database, posters/, the key.
        wanted = [
            m
            for name, m in members.items()
            if name in (MANIFEST, DATABASE, KEY) or name.startswith(f"{POSTERS}/")
        ]
        tar.extractall(work, members=wanted, filter="data")
        staged = Path(work) / top

        snapshot = staged / DATABASE
        if _sha256(snapshot) != manifest["database"]["sha256"]:
            raise BackupError("the database in the archive does not match its checksum")
        restoring_key = (staged / KEY).is_file() and key_file is not None
        if restoring_key and key_file is not None and key_file.exists() and not force:
            raise BackupError(f"{key_file} already exists; pass --force to replace it")

        # Checks passed: from here on, write. The database first, since it
        # is what the rest belongs to; its old WAL would otherwise be
        # replayed onto the restored file.
        database.parent.mkdir(parents=True, exist_ok=True)
        for sidecar in ("-wal", "-shm"):
            Path(str(database) + sidecar).unlink(missing_ok=True)
        shutil.move(str(snapshot), database)

        restored_posters = 0
        if posters is not None and (staged / POSTERS).is_dir():
            for source in (staged / POSTERS).rglob("*"):
                if source.is_file():
                    target = posters / source.relative_to(staged / POSTERS)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    shutil.move(str(source), target)
                    restored_posters += 1

        key_restored = False
        if restoring_key and key_file is not None:
            key_file.parent.mkdir(parents=True, exist_ok=True)
            shutil.move(str(staged / KEY), key_file)
            os.chmod(key_file, 0o600)
            key_restored = True
    return RestoreReport(
        database=database, posters=restored_posters, key_restored=key_restored, manifest=manifest
    )
