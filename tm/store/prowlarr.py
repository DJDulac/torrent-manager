"""The single Prowlarr server, if one is configured.

Prowlarr is optional throughout: nothing here failing should stop the
service from showing what the instances already told it.
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any

from tm import secret
from tm.store.base import NotFoundError, StoreBase, StoreError, now

__all__ = ["ProwlarrConfig", "ProwlarrQueries"]


@dataclass(slots=True)
class ProwlarrConfig:
    base_url: str = ""
    #: Never serialised: it is replayed to Prowlarr, not shown.
    api_key: str = ""
    enabled: bool = True
    last_sync_at: int = 0
    last_error: str = ""
    undecryptable: bool = False

    def as_json(self) -> dict[str, Any]:
        # `configured` is what the settings page branches on. A row that
        # exists at all means Prowlarr is set up; without this key the page
        # reads undefined and reports a working server as unconfigured.
        out: dict[str, Any] = {
            "configured": True,
            "base_url": self.base_url,
            "enabled": self.enabled,
        }
        if self.last_sync_at:
            out["last_sync_at"] = self.last_sync_at
        if self.last_error:
            out["last_error"] = self.last_error
        if self.undecryptable:
            out["undecryptable"] = True
        # Whether a key is stored, never the key.
        out["api_key_set"] = bool(self.api_key) or self.undecryptable
        return out


class ProwlarrQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    async def get_prowlarr(self) -> ProwlarrConfig:
        row = await self.fetch_one(
            "SELECT base_url, api_key_enc, enabled, last_sync_at, last_error "
            "FROM prowlarr WHERE id = 1"
        )
        if row is None:
            raise NotFoundError("Prowlarr is not configured")
        cfg = ProwlarrConfig(
            base_url=row[0],
            enabled=bool(row[2]),
            last_sync_at=row[3] or 0,
            last_error=row[4] or "",
        )
        if self.box is not None and row[1]:
            try:
                cfg.api_key = self.box.open(row[1], secret.ad("prowlarr", 1))
            except secret.UndecryptableError:
                cfg.undecryptable = True
        return cfg

    async def set_prowlarr(self, cfg: ProwlarrConfig) -> None:
        """Store the configuration.

        An empty API key keeps the stored one, so the UI never has to
        round-trip the secret.
        """
        if self.box is None:
            raise StoreError("store: no encryption key available")

        key = cfg.api_key
        if not key:
            try:
                key = (await self.get_prowlarr()).api_key
            except NotFoundError:
                key = ""
        sealed = self.box.seal(key, secret.ad("prowlarr", 1)) if key else b""

        await self.execute(
            """INSERT INTO prowlarr (id, base_url, api_key_enc, enabled) VALUES (1,?,?,?)
               ON CONFLICT(id) DO UPDATE SET base_url=excluded.base_url,
                   api_key_enc=excluded.api_key_enc, enabled=excluded.enabled""",
            (cfg.base_url.rstrip("/"), sealed, cfg.enabled),
        )
        self.bump_revision()

    async def set_prowlarr_sync_result(self, sync_error: str) -> None:
        """Record the outcome of a sync attempt.

        A failed sync must not clear the last-success timestamp: "it worked
        an hour ago and has failed since" is a different situation from "it
        has never worked".
        """
        timestamp = 0 if sync_error else now()
        await self.execute(
            """UPDATE prowlarr
               SET last_error = ?,
                   last_sync_at = CASE WHEN ? > 0 THEN ? ELSE last_sync_at END
               WHERE id = 1""",
            (sync_error, timestamp, timestamp),
        )

    async def delete_prowlarr(self) -> None:
        """Remove the configuration.

        Trackers keep their policies and categories; they are simply no
        longer Prowlarr-synced.
        """
        async with self.transaction() as conn:
            await conn.execute("DELETE FROM prowlarr WHERE id = 1")
            await conn.execute("UPDATE trackers SET prowlarr_synced = 0, prowlarr_id = 0")
        self.bump_revision()

    async def rotate_secrets(self, new_box: secret.Box) -> int:
        """Re-encrypt every stored credential under a new box, in one
        transaction: a partial rotation would leave some rows unreadable
        under either key.

        Every sealed column is listed in SEALED; one left out would be
        unreadable after a rotation, as the TMDB key and the upload announce
        URLs once were."""
        if self.box is None:
            raise StoreError("refusing to rotate: there is no current key")
        opened: list[tuple[str, str, str, int, str, str]] = []
        unreadable: list[str] = []
        for table, key_column, column, kind in SEALED:
            for row_id, blob in await self.fetch_all(
                f"SELECT {key_column}, {column} FROM {table} WHERE {column} IS NOT NULL"
            ):
                if not blob:
                    continue
                ad = secret.ad(kind, int(row_id))
                try:
                    opened.append(
                        (table, key_column, column, int(row_id), ad, self.box.open(blob, ad))
                    )
                except secret.UndecryptableError:
                    unreadable.append(f"{table} {row_id}")
        if unreadable:
            raise StoreError(
                "refusing to rotate: some secrets cannot be read under the current key "
                f"({', '.join(unreadable)}); re-enter them first"
            )
        async with self.transaction() as conn:
            for table, key_column, column, row_id, ad, plain in opened:
                await conn.execute(
                    f"UPDATE {table} SET {column} = ? WHERE {key_column} = ?",
                    (new_box.seal(plain, ad), row_id),
                )
        self.box = new_box
        return len(opened)


#: Every sealed column: (table, its key, the column, the kind its
#: associated data is bound to).
SEALED = (
    ("instances", "id", "password_enc", "instance"),
    ("prowlarr", "id", "api_key_enc", "prowlarr"),
    ("tmdb", "id", "api_key_enc", "tmdb"),
    ("tracker_uploads", "tracker_id", "announce_enc", "upload"),
    ("tracker_accounts", "tracker_id", "secret_enc", "tracker-account"),
    ("tracker_accounts", "tracker_id", "session_enc", "tracker-session"),
    ("cross_seed_matches", "id", "torrent_enc", "cross-seed-torrent"),
    ("ssh_identity", "id", "private_enc", "ssh-key"),
)
