"""``tm backup`` and ``tm restore``."""

from __future__ import annotations

import time
from pathlib import Path
from typing import Annotated

import typer

from tm import backup as tm_backup
from tm.cli import EXIT_CONFIG, app
from tm.cli.common import confirm, state_of
from tm.cli.output import format_bytes
from tm.library.lookup import poster_dir


@app.command("backup")
def backup(
    ctx: typer.Context,
    file: Annotated[
        Path | None,
        typer.Option(
            "--file", "-f", help="the archive to write; tm-backup-<time>.tar.gz by default"
        ),
    ] = None,
    include_key: Annotated[
        bool,
        typer.Option(
            "--include-key",
            help="also archive the encryption key — the archive then unlocks every stored credential",
        ),
    ] = False,
    no_posters: Annotated[
        bool, typer.Option("--no-posters", help="leave the TMDB poster cache out")
    ] = False,
) -> None:
    """Back up the database and the poster cache into one .tar.gz.

    Safe while `tm serve` runs: the database is snapshotted, not copied. The
    encryption key is left out unless asked for — keep it somewhere else.
    """
    state = state_of(ctx)
    cfg = state.cfg
    target = file or Path(f"tm-backup-{time.strftime('%Y%m%d-%H%M%S')}.tar.gz")
    try:
        report = tm_backup.backup(
            cfg.database.path,
            target,
            posters=None if no_posters else poster_dir(cfg.database.path),
            key_file=tm_backup.key_path(cfg.database.path, cfg.security.secret_key_file),
            include_key=include_key,
        )
    except tm_backup.BackupError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_CONFIG) from err
    typer.echo(
        f"wrote {report.path} ({format_bytes(report.size)}): database at schema "
        f"{report.schema_version}, {report.posters} posters"
    )
    if report.includes_key:
        typer.echo(
            "the archive holds the encryption key: anyone with it can read every stored "
            "credential. Keep it as you would the key.",
            err=True,
        )
    elif not cfg.security.secret_key:
        typer.echo(
            f"the encryption key is not in the archive; restoring needs "
            f"{tm_backup.key_path(cfg.database.path, cfg.security.secret_key_file)} too",
            err=True,
        )


@app.command("restore")
def restore(
    ctx: typer.Context,
    archive: Annotated[Path, typer.Argument(help="a .tar.gz written by `tm backup`")],
    force: Annotated[
        bool, typer.Option("--force", help="replace an existing database (and key, if archived)")
    ] = False,
) -> None:
    """Restore a backup. Stop `tm serve` first: the database is replaced
    underneath anything that has it open."""
    state = state_of(ctx)
    cfg = state.cfg
    if force and Path(cfg.database.path).exists():
        confirm(state, f"Replace {cfg.database.path} with the database in {archive}?")
    try:
        report = tm_backup.restore(
            archive,
            cfg.database.path,
            posters=poster_dir(cfg.database.path),
            key_file=tm_backup.key_path(cfg.database.path, cfg.security.secret_key_file),
            force=force,
        )
    except tm_backup.BackupError as err:
        typer.echo(f"tm: {err}", err=True)
        raise typer.Exit(EXIT_CONFIG) from err
    made = time.strftime("%Y-%m-%d %H:%M", time.localtime(report.manifest.get("created_at", 0)))
    typer.echo(
        f"restored {report.database} from the backup of {made} (schema "
        f"{report.manifest.get('schema_version')}), {report.posters} posters"
        + (", and the encryption key" if report.key_restored else "")
    )
    if not report.key_restored:
        typer.echo(
            "the archive held no encryption key: put the original key file back, or the "
            "stored credentials cannot be decrypted",
            err=True,
        )
