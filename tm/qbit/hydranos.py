"""Hydranos, through its qBittorrent-compatible API.

Hydranos (https://github.com/Kheopsian/Hydranos) is a BitTorrent client
built to seed very large libraries. Its ``/api/v2`` shim answers the calls
tm makes of qBittorrent, with differences this client smooths over — the
rest of tm sees an instance like any other:

* **Sync has no deltas.** ``sync/maindata`` always sends every torrent,
  ``full_update`` set. Passed on as it is, each poll would read as a
  resync: every row rewritten, pushed to every browser, and the store
  reconciled. The client keeps the last snapshot and hands the poller
  what changed, as qBittorrent would.
* **Engines.** Each torrent lives in an engine — race, for new releases,
  or hoard, for the long-term library. A torrent with no category reports
  its engine's name as its category; it is given back an empty category
  and the engine as its own field. A categorised torrent's engine is its
  category's mode, read from the native API.
* **Renames** are absent from the shim (404). The native
  ``/api/torrents/<hash>/files/rename`` points a stopped torrent's file at
  another path, which is what a renamed cross-seed match needs.
* **No automatic torrent management**, so turning it on or off is refused
  plainly rather than with a 404.

The shim's session cookie (``SID``) also opens the native API, so one login
serves both.
"""

from __future__ import annotations

import json
import time
from typing import Any

from tm.qbit.client import Client, ForbiddenError, MainData, QbitError, UnauthorisedError

__all__ = ["ENGINE_FIELD", "HydranosClient"]

#: The field a torrent's engine is given under, beside qBittorrent's own.
ENGINE_FIELD = "engine"
#: How long the engines and the categories' modes are kept: they change by
#: hand, rarely, and a stale one only mislabels an engine for a minute.
LAYOUT_TTL = 60.0
#: The two engines every Hydranos has; extra ones are named by their id.
DEFAULT_ENGINES = ("race", "hoard")


class HydranosClient(Client):
    """A :class:`Client` for Hydranos; see the module's docstring."""

    def __init__(self, *args: Any, **kwargs: Any) -> None:
        super().__init__(*args, **kwargs)
        #: The last full snapshot, by hash, normalised.
        self._snapshot: dict[str, dict[str, Any]] = {}
        self._rid = 0
        self._engines: set[str] = set(DEFAULT_ENGINES)
        self._modes: dict[str, str] = {}
        self._layout_at = 0.0

    # ── The native API ───────────────────────────────────────────────────

    async def _native(self, method: str, path: str, body: dict[str, Any] | None = None) -> Any:
        """A call to ``/api/<path>``, under the shim's session; re-logged
        in once if the session lapsed (an hour idle, or a restart)."""

        def build() -> Any:
            return self._http.build_request(
                method,
                f"{self.cfg.base_url}/api/{path}",
                json=body,
                headers={"Referer": self.cfg.base_url},
            )

        await self._ensure_login()
        try:
            raw = await self._send(build())
        except (ForbiddenError, UnauthorisedError):
            self._logged_in = False
            await self._ensure_login()
            raw = await self._send(build())
        if not raw:
            return None
        try:
            return json.loads(raw)
        except ValueError as err:
            raise QbitError(f"hydranos: decoding /api/{path}: {err}") from err

    async def _login_locked(self) -> None:
        await super()._login_locked()
        # The shim says it is qBittorrent 4.6.0, always: the real version,
        # when the health answer carries one, says more.
        self._app_version = "Hydranos"
        try:
            health = await self._send(
                self._http.build_request("GET", f"{self.cfg.base_url}/health")
            )
            version = json.loads(health).get("version") if health else None
        except (QbitError, ValueError, AttributeError):
            version = None
        if isinstance(version, str) and version.strip():
            self._app_version = f"Hydranos {version.strip().removeprefix('v')}"

    async def _layout(self) -> None:
        """Refresh the engines and the categories' modes when stale. A
        failure keeps what was known: the poll itself must not fail on it."""
        if time.monotonic() - self._layout_at < LAYOUT_TTL and self._layout_at:
            return
        self._layout_at = time.monotonic()
        try:
            engines = await self._native("GET", "engines")
            categories = await self._native("GET", "categories")
        except QbitError as err:
            self._log.debug("reading hydranos engines", error=str(err))
            return
        if isinstance(engines, dict):
            engines = engines.get("engines", engines.get("items", []))
        found = {str(e.get("id")) for e in engines or [] if isinstance(e, dict) and e.get("id")}
        self._engines = found | set(DEFAULT_ENGINES)
        self._modes = _modes(categories)

    # ── Sync ─────────────────────────────────────────────────────────────

    async def sync_main_data(self, rid: int = 0) -> MainData:
        data = await super().sync_main_data(rid)
        await self._layout()
        current = {h: self._normalise(dict(f)) for h, f in data.torrents.items()}
        # The shim calls an uncategorised torrent's engine its category.
        categories = {
            n: p for n, p in data.categories.items() if n not in self._engines or n in self._modes
        }
        previous, self._snapshot = self._snapshot, current
        if rid == 0 or rid != self._rid or not previous:
            # Asked for everything — a first poll, or after a failure.
            self._rid += 1
            data.rid, data.full_update, data.torrents = self._rid, True, current
            data.categories = categories
            return data

        changed: dict[str, dict[str, Any]] = {}
        for torrent_hash, fields in current.items():
            before = previous.get(torrent_hash)
            if before is None:
                changed[torrent_hash] = fields
                continue
            delta = {k: v for k, v in fields.items() if before.get(k) != v}
            if delta:
                changed[torrent_hash] = delta
        self._rid += 1
        return MainData(
            rid=self._rid,
            full_update=False,
            torrents=changed,
            torrents_removed=[h for h in previous if h not in current],
            categories=categories,
            tags=data.tags,
            server_state=data.server_state,
        )

    def _normalise(self, fields: dict[str, Any]) -> dict[str, Any]:
        category = str(fields.get("category") or "")
        if category in self._engines and category not in self._modes:
            fields["category"] = ""
            fields[ENGINE_FIELD] = category
        else:
            fields[ENGINE_FIELD] = self._modes.get(category, "race" if category else "")
        return fields

    # ── What the shim lacks ──────────────────────────────────────────────

    async def rename_file(self, torrent_hash: str, old_path: str, new_path: str) -> None:
        """Point a stopped torrent's file at another path. The native call
        takes a multi-file torrent's paths below its folder, and the folder
        apart."""
        old_folder, _, old_rest = old_path.partition("/")
        new_folder, _, new_rest = new_path.partition("/")
        if not old_rest or not new_rest:
            # A single file: no folder, the path is the file.
            body: dict[str, Any] = {"from": old_path, "to": new_path}
        else:
            body = {"from": old_rest, "to": new_rest, "from_folder": old_folder}
            if new_folder != old_folder:
                body["folder"] = new_folder
        await self._native("POST", f"torrents/{torrent_hash}/files/rename", body)

    async def rename_folder(self, torrent_hash: str, old_path: str, new_path: str) -> None:
        raise QbitError("hydranos: folders are renamed file by file, not as a folder")

    async def set_auto_management(self, hashes: list[str], enabled: bool) -> None:
        raise QbitError("hydranos: it has no automatic torrent management")


def _modes(categories: Any) -> dict[str, str]:
    """Each category's engine: its mode, race unless it says hoard."""
    if isinstance(categories, dict):
        categories = categories.get("categories", categories.get("items", categories))
    if isinstance(categories, dict):
        entries = [{"name": name, **(entry or {})} for name, entry in categories.items()]
    else:
        entries = [e for e in categories or [] if isinstance(e, dict)]
    out = {}
    for entry in entries:
        name = str(entry.get("name") or "")
        if name:
            out[name] = "hoard" if str(entry.get("mode") or "").lower() == "hoard" else "race"
    return out
