"""Backups: what goes in, what does not, and what restoring refuses."""

from __future__ import annotations

import io
import json
import os
import sqlite3
import stat
import tarfile
from pathlib import Path

import pytest
from typer.testing import CliRunner

from tm import backup as tm_backup
from tm.cli import EXIT_CONFIG, _register_subcommands, app
from tm.models import Torrent
from tm.store import Store

_register_subcommands()


@pytest.fixture
def posters(tmp_path: Path) -> Path:
    directory = tmp_path / "tm-posters" / "w342"
    directory.mkdir(parents=True)
    (directory / "boss.jpg").write_bytes(b"poster")
    # A download in progress, written beside and renamed: never archived.
    (directory / "half.jpg.part").write_bytes(b"half")
    return tmp_path / "tm-posters"


def db_file(store: Store) -> str:
    return str(store.path)  # type: ignore[attr-defined]


def rows(path: Path | str, sql: str) -> list[tuple]:
    conn = sqlite3.connect(path)
    try:
        return conn.execute(sql).fetchall()
    finally:
        conn.close()


async def test_a_backup_while_the_database_is_open_and_written(
    store: Store, seeded, tmp_path: Path, posters: Path
) -> None:
    """The store holds its connections in WAL mode, as `tm serve` does; the
    last write sits in the WAL, not the main file. A file copy would miss it."""
    await store.upsert_torrents(seeded["a"].id, [Torrent(hash="late0001", name="Written last")])
    archive = tmp_path / "out" / "b.tar.gz"
    report = tm_backup.backup(db_file(store), archive, posters=posters)

    assert report.posters == 1 and not report.includes_key
    with tarfile.open(archive) as tar:
        names = sorted(m.name.split("/", 1)[1] for m in tar.getmembers())
        top = tar.getmembers()[0].name.split("/")[0]
        manifest = json.loads(tar.extractfile(f"{top}/manifest.json").read())
        tar.extract(f"{top}/tm.db", tmp_path / "x", filter="data")
    assert names == ["manifest.json", "posters/w342/boss.jpg", "tm.db"]
    assert manifest["schema_version"] == report.schema_version > 0
    snapshot = tmp_path / "x" / top / "tm.db"
    assert rows(snapshot, "SELECT name FROM torrents WHERE infohash = 'late0001'") == [
        ("Written last",)
    ]
    assert rows(snapshot, "PRAGMA journal_mode") == [("delete",)], "one self-contained file"


async def test_the_archive_is_owner_only(store: Store, tmp_path: Path) -> None:
    archive = tmp_path / "b.tar.gz"
    tm_backup.backup(db_file(store), archive)
    assert stat.S_IMODE(archive.stat().st_mode) == 0o600


async def test_the_key_stays_out_unless_asked(store: Store, tmp_path: Path) -> None:
    key = tmp_path / "tm.db.key"
    key.write_text("the-key\n")
    tm_backup.backup(db_file(store), tmp_path / "without.tar.gz", key_file=key)
    tm_backup.backup(db_file(store), tmp_path / "with.tar.gz", key_file=key, include_key=True)
    for name, expected in (("without.tar.gz", False), ("with.tar.gz", True)):
        with tarfile.open(tmp_path / name) as tar:
            assert any(m.name.endswith("/tm.db.key") for m in tar.getmembers()) is expected


async def test_including_a_key_that_does_not_exist_is_refused(store: Store, tmp_path: Path) -> None:
    with pytest.raises(tm_backup.BackupError, match="no key file"):
        tm_backup.backup(
            db_file(store), tmp_path / "b.tar.gz", key_file=tmp_path / "absent", include_key=True
        )
    assert not (tmp_path / "b.tar.gz").exists()


async def test_an_existing_archive_is_never_overwritten(store: Store, tmp_path: Path) -> None:
    archive = tmp_path / "b.tar.gz"
    archive.write_bytes(b"precious")
    with pytest.raises(tm_backup.BackupError, match="already exists"):
        tm_backup.backup(db_file(store), archive)
    assert archive.read_bytes() == b"precious"


# ── Restoring ────────────────────────────────────────────────────────────


@pytest.fixture
async def archive(store: Store, seeded, tmp_path: Path, posters: Path) -> Path:
    key = tmp_path / "tm.db.key"
    key.write_text("the-key\n")
    path = tmp_path / "b.tar.gz"
    tm_backup.backup(db_file(store), path, posters=posters, key_file=key, include_key=True)
    return path


async def test_a_round_trip(archive: Path, tmp_path: Path) -> None:
    target = tmp_path / "elsewhere"
    report = tm_backup.restore(
        archive,
        str(target / "tm.db"),
        posters=target / "tm-posters",
        key_file=target / "tm.db.key",
    )
    assert rows(target / "tm.db", "SELECT COUNT(*) FROM torrents") == [(5,)]
    assert (target / "tm-posters" / "w342" / "boss.jpg").read_bytes() == b"poster"
    assert report.key_restored and (target / "tm.db.key").read_text() == "the-key\n"
    assert stat.S_IMODE((target / "tm.db.key").stat().st_mode) == 0o600


async def test_an_existing_database_needs_force(archive: Path, tmp_path: Path) -> None:
    target = tmp_path / "live.db"
    target.write_bytes(b"current")
    Path(str(target) + "-wal").write_bytes(b"stale wal")
    with pytest.raises(tm_backup.BackupError, match="--force"):
        tm_backup.restore(archive, str(target))
    assert target.read_bytes() == b"current"

    tm_backup.restore(archive, str(target), force=True)
    assert rows(target, "SELECT COUNT(*) FROM torrents") == [(5,)]
    assert not Path(str(target) + "-wal").exists(), "an old WAL would be replayed onto it"


async def test_an_existing_key_is_checked_before_anything_is_written(
    archive: Path, tmp_path: Path
) -> None:
    key = tmp_path / "restored" / "tm.db.key"
    key.parent.mkdir()
    key.write_text("another key\n")
    target = tmp_path / "restored" / "tm.db"
    with pytest.raises(tm_backup.BackupError, match=r"tm\.db\.key already exists"):
        tm_backup.restore(archive, str(target), key_file=key)
    assert not target.exists(), "refused before the database was put in place"


def _rewrite(archive: Path, change) -> Path:
    """A copy of an archive with its members passed through ``change``."""
    out = archive.with_name("changed.tar.gz")
    with tarfile.open(archive) as src, tarfile.open(out, "w:gz") as dst:
        for member in src.getmembers():
            data = src.extractfile(member).read() if member.isfile() else None
            member, data = change(member, data)
            dst.addfile(member, io.BytesIO(data) if data is not None else None)
    return out


async def test_a_database_that_does_not_match_its_checksum_is_refused(
    archive: Path, tmp_path: Path
) -> None:
    def corrupt(member, data):
        if member.name.endswith("/tm.db"):
            data = data[:-1] + bytes([data[-1] ^ 1])
        return member, data

    with pytest.raises(tm_backup.BackupError, match="checksum"):
        tm_backup.restore(_rewrite(archive, corrupt), str(tmp_path / "r" / "tm.db"))
    assert not (tmp_path / "r" / "tm.db").exists()


async def test_an_entry_outside_the_archive_is_refused(archive: Path, tmp_path: Path) -> None:
    def escape(member, data):
        if member.name.endswith("/manifest.json"):
            member.name = member.name.split("/")[0] + "/../../evil.txt"
        return member, data

    with pytest.raises(tm_backup.BackupError, match="unexpected entry"):
        tm_backup.restore(_rewrite(archive, escape), str(tmp_path / "r" / "tm.db"))
    assert not (tmp_path.parent / "evil.txt").exists()


async def test_a_format_it_does_not_know_is_refused(archive: Path, tmp_path: Path) -> None:
    def future(member, data):
        if member.name.endswith("/manifest.json"):
            manifest = json.loads(data)
            manifest["format"] = 99
            data = json.dumps(manifest).encode()
            member.size = len(data)
        return member, data

    with pytest.raises(tm_backup.BackupError, match="format 99"):
        tm_backup.restore(_rewrite(archive, future), str(tmp_path / "r" / "tm.db"))


async def test_something_that_is_not_an_archive(tmp_path: Path) -> None:
    junk = tmp_path / "junk.tar.gz"
    junk.write_bytes(b"not gzip")
    with pytest.raises(tm_backup.BackupError, match="cannot read"):
        tm_backup.restore(junk, str(tmp_path / "r" / "tm.db"))


# ── The commands ─────────────────────────────────────────────────────────


def test_backup_and_restore_from_the_command_line(tmp_path: Path) -> None:
    runner = CliRunner()

    def config(db: Path) -> Path:
        path = db.parent / "config.yaml"
        db.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(f"database:\n  path: {db}\nlog:\n  level: error\n")
        return path

    source = config(tmp_path / "a" / "tm.db")
    assert runner.invoke(app, ["--config", str(source), "migrate"]).exit_code == 0
    archive = tmp_path / "b.tar.gz"
    made = runner.invoke(app, ["--config", str(source), "backup", "-f", str(archive)])
    assert made.exit_code == 0, made.output
    assert "not in the archive" in made.stderr, "says where the key is, since it is not included"

    again = runner.invoke(app, ["--config", str(source), "backup", "-f", str(archive)])
    assert again.exit_code == EXIT_CONFIG

    target = config(tmp_path / "b" / "tm.db")
    restored = runner.invoke(app, ["--config", str(target), "restore", str(archive)])
    assert restored.exit_code == 0, restored.output
    assert "no encryption key" in restored.stderr
    assert os.path.exists(tmp_path / "b" / "tm.db")
