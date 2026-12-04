"""Fakes for cross-seed: a qBittorrent instance with a disk, and an indexer.

The instance keeps what each file on its disk holds, so a recheck finds
what a real one would: a release pointed at the held files passes, one
whose bytes differ does not, and a rename changes where it looks.
"""

from __future__ import annotations

import email.parser
import email.policy
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from urllib.parse import parse_qs

import httpx

from tm.indexer import Item, LocalInfo, Result
from tm.models import TrackerRef
from tm.prowlarr import Release
from tm.torrentfile import parse_meta
from tm.torrentfile.bencode import encode


def build_torrent(
    name: str,
    files: list[tuple[str, int]],
    *,
    pieces: bytes = b"\x01" * 20,
    piece_length: int = 16384,
    tracker: str = "hd",
    single: bool = False,
) -> bytes:
    """A .torrent of ``files`` — paths below its folder — or of one file
    named ``name`` when ``single``."""
    info: dict[bytes, Any] = {b"name": name.encode(), b"piece length": piece_length}
    info[b"pieces"] = pieces
    info[b"private"] = 1
    # Each private tracker marks its own: the same content, another infohash.
    info[b"source"] = tracker.upper().encode()
    if single:
        info[b"length"] = files[0][1]
    else:
        info[b"files"] = [
            {b"length": size, b"path": [p.encode() for p in path.split("/")]}
            for path, size in files
        ]
    return encode(
        {b"announce": f"https://{tracker}.example/announce/PASSKEY".encode(), b"info": info}
    )


@dataclass
class FakeTorrent:
    name: str
    save_path: str
    #: (path under the save path, size, what it holds)
    files: list[list[Any]]
    data: bytes = b""
    state: str = "uploading"
    progress: float = 1.0
    category: str = ""
    tags: str = ""
    checks: int = 0


@dataclass
class FakeInstance:
    """A qBittorrent, its torrents, and the disk under them."""

    #: absolute path → what the file there holds
    disk: dict[str, str] = field(default_factory=dict)
    torrents: dict[str, FakeTorrent] = field(default_factory=dict)
    categories: dict[str, str] = field(default_factory=dict)
    #: What each release's file holds, by infohash: added torrents take
    #: their files' contents from here.
    contents: dict[str, list[str]] = field(default_factory=dict)
    added: list[dict[str, str]] = field(default_factory=list)
    calls: list[tuple[str, dict[str, str]]] = field(default_factory=list)
    #: A real folder standing for qBittorrent's /data: a recheck reads the
    #: files there — the ones SSH linked — rather than ``disk``.
    root: Path | None = None

    def _on_disk(self, path: str) -> str | None:
        if self.root is not None and path.startswith("/data/"):
            real = self.root / path.removeprefix("/data/")
            return real.read_text() if real.is_file() else None
        return self.disk.get(path)

    def hold(self, infohash: str, data: bytes, save_path: str, contents: list[str]) -> None:
        """A complete torrent whose files are on the disk."""
        meta = parse_meta(data)
        files = [
            [meta.disk_path(f), f.length, c]
            for f, c in zip(meta.content_files, contents, strict=True)
        ]
        for path, _, content in files:
            self.disk[f"{save_path}/{path}"] = content
        self.torrents[infohash] = FakeTorrent(
            name=meta.name, save_path=save_path, files=files, data=data
        )

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def _form(self, request: httpx.Request) -> dict[str, str]:
        if request.method == "GET":
            return dict(request.url.params)
        return {k: v[0] for k, v in parse_qs(request.content.decode()).items()}

    def _multipart(self, request: httpx.Request) -> tuple[dict[str, str], bytes]:
        head = f"Content-Type: {request.headers['content-type']}\r\n\r\n".encode()
        message = email.parser.BytesParser(policy=email.policy.HTTP).parsebytes(
            head + request.content
        )
        fields, data = {}, b""
        for part in message.iter_parts():
            name = part.get_param("name", header="content-disposition")
            payload = part.get_payload(decode=True) or b""
            if name == "torrents":
                data = payload
            else:
                fields[str(name)] = payload.decode()
        return fields, data

    def _recheck(self, torrent: FakeTorrent) -> float:
        total = sum(size for _, size, _ in torrent.files)
        held = sum(
            size
            for path, size, content in torrent.files
            if self._on_disk(f"{torrent.save_path}/{path}") == content
        )
        return held / total if total else 0.0

    def handle(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path.removeprefix("/api/v2/")
        if path == "auth/login":
            return httpx.Response(200, text="Ok.", headers={"set-cookie": "SID=x; path=/"})
        if path == "app/webapiVersion":
            return httpx.Response(200, text="2.11.2")
        if path == "app/version":
            return httpx.Response(200, text="v5.0.0")
        if path == "torrents/add":
            fields, data = self._multipart(request)
            self.added.append(fields)
            meta = parse_meta(data)
            contents = self.contents.get(meta.infohash, ["?"] * len(meta.content_files))
            direct = fields.get("skip_checking") == "true"
            self.torrents[meta.infohash] = FakeTorrent(
                name=meta.name,
                save_path=fields.get("savepath", ""),
                files=[
                    [meta.disk_path(f), f.length, c]
                    for f, c in zip(meta.content_files, contents, strict=True)
                ],
                data=data,
                state="uploading" if direct else "stoppedDL",
                progress=1.0 if direct else 0.0,
                category=fields.get("category", ""),
                tags=fields.get("tags", ""),
            )
            return httpx.Response(200, text="Ok.")
        form = self._form(request)
        self.calls.append((path, form))
        if path == "torrents/info":
            out = []
            for h in form.get("hashes", "").split("|"):
                t = self.torrents.get(h)
                if t is None:
                    continue
                if t.state == "checkingDL":
                    # A recheck takes one look to finish.
                    t.checks += 1
                    if t.checks > 1:
                        t.progress = self._recheck(t)
                        t.state = "stoppedUP" if t.progress >= 1 else "stoppedDL"
                out.append(
                    {
                        "hash": h,
                        "name": t.name,
                        "state": t.state,
                        "progress": t.progress,
                        "save_path": t.save_path,
                    }
                )
            return httpx.Response(200, json=out)
        torrent = self.torrents.get(form.get("hash", ""))
        if path == "torrents/files":
            if torrent is None:
                return httpx.Response(404)
            return httpx.Response(
                200,
                json=[
                    {"index": i, "name": p, "size": s, "priority": 1, "progress": 1}
                    for i, (p, s, _) in enumerate(torrent.files)
                ],
            )
        if path == "torrents/export":
            return httpx.Response(200, content=torrent.data) if torrent else httpx.Response(404)
        if path == "torrents/renameFile":
            for f in torrent.files if torrent else []:
                if f[0] == form["oldPath"]:
                    f[0] = form["newPath"]
            return httpx.Response(200)
        hashes = form.get("hashes", "").split("|")
        if path == "torrents/recheck":
            for h in hashes:
                self.torrents[h].state, self.torrents[h].checks = "checkingDL", 0
            return httpx.Response(200)
        if path == "torrents/start":
            for h in hashes:
                self.torrents[h].state = "uploading"
            return httpx.Response(200)
        if path == "torrents/delete":
            assert form.get("deleteFiles") == "false", "a cross-seed never deletes data"
            for h in hashes:
                self.torrents.pop(h, None)
            return httpx.Response(200)
        if path == "torrents/categories":
            return httpx.Response(
                200, json={n: {"name": n, "savePath": p} for n, p in self.categories.items()}
            )
        if path == "torrents/createCategory":
            self.categories[form["category"]] = form.get("savePath", "")
            return httpx.Response(200)
        return httpx.Response(200)


@dataclass
class FakeIndexer:
    """Prowlarr's search as the worker sees it: items, then the .torrent
    of the one asked for."""

    #: (tracker slug, title, .torrent)
    releases: list[tuple[str, str, bytes]] = field(default_factory=list)
    searches: list[Any] = field(default_factory=list)
    downloads: list[str] = field(default_factory=list)

    async def search(self, request: Any) -> Result:
        self.searches.append(request)
        items = []
        for i, (slug, title, data) in enumerate(self.releases):
            if slug not in request.trackers:
                continue
            items.append(
                Item(
                    guid=f"g{i}",
                    title=title,
                    tracker=TrackerRef(slug=slug, name=slug.upper()),
                    size=parse_meta(data).total_length,
                    downloadable=True,
                    local=LocalInfo(),
                )
            )
        return Result(items=items)

    def release(self, guid: str) -> Release | None:
        return Release(guid=guid, download_url=f"https://x/{guid}")

    async def download(self, release: Release) -> bytes:
        self.downloads.append(release.guid)
        return self.releases[int(release.guid[1:])][2]
