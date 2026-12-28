"""A fake Hydranos: its qBittorrent shim, with the differences its
documentation states, and the few native routes tm uses.

Modelled on Hydranos 4.4's docs (docs/API.md and the wiki's "qBittorrent
Shim and Automation"): every sync is a full one, an uncategorised torrent
reports its engine as its category, renames and automatic management are
missing from the shim, and the native API takes the shim's session.
"""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any

import httpx

from tests.fake_qbit import FakeQbit

SID = "hydranos-session"


@dataclass
class FakeHydranos(FakeQbit):
    api_version: str = "2.9.3"
    app_version: str = "v4.6.0"
    version: str = "4.4.0"
    #: name → (save path, mode).
    modes: dict[str, tuple[str, str]] = field(
        default_factory=lambda: {"films": ("/d/films", "hoard"), "tv": ("/d/tv", "race")}
    )
    #: Bodies of the native renames, in order.
    renames: list[tuple[str, dict[str, Any]]] = field(default_factory=list)
    rid: int = 0

    def handle(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if path.startswith("/api/v2/"):
            return self._shim(request, path.removeprefix("/api/v2/"))
        self.requests.append(request)
        if path == "/health":
            return httpx.Response(200, json={"status": "healthy", "version": self.version})
        if SID not in request.headers.get("cookie", ""):
            return httpx.Response(401, json={"error": "Invalid or missing API key"})
        if path == "/api/engines":
            return httpx.Response(
                200, json=[{"id": "race", "role": "race"}, {"id": "hoard", "role": "hoard"}]
            )
        if path == "/api/categories":
            return httpx.Response(
                200,
                json=[
                    {"name": name, "save_path": save, "mode": mode}
                    for name, (save, mode) in self.modes.items()
                ],
            )
        if path.startswith("/api/torrents/") and path.endswith("/files/rename"):
            torrent_hash = path.split("/")[3]
            self.renames.append((torrent_hash, json.loads(request.content)))
            return httpx.Response(200, json={"ok": True, "files": []})
        return httpx.Response(404, json={"error": "not found"})

    def _shim(self, request: httpx.Request, path: str) -> httpx.Response:
        if path == "auth/login":
            response = super().handle(request)
            if response.status_code == 200 and response.text == "Ok.":
                response.headers["set-cookie"] = f"SID={SID}; Path=/; HttpOnly; SameSite=Lax"
            return response
        if path in ("torrents/renameFile", "torrents/renameFolder", "torrents/setAutoManagement"):
            self.requests.append(request)
            return httpx.Response(404, text="Not Found")
        if path == "sync/maindata":
            self.requests.append(request)
            self.rid += 1
            return httpx.Response(
                200,
                json={
                    # Never a delta: every torrent, every time.
                    "rid": self.rid,
                    "full_update": True,
                    "torrents": self.torrents,
                    "categories": {
                        name: {"name": name, "savePath": save}
                        for name, (save, _) in self.modes.items()
                    },
                    "tags": [],
                    "server_state": {},
                },
            )
        return super().handle(request)
