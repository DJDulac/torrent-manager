"""FlareSolverr: a headless browser that passes the bot check some trackers
put in front of their site (Cloudflare), and fetches the page for tm.

It plugs in as an httpx transport, under the engines: a request for the
site becomes a ``request.get`` or ``request.post`` to FlareSolverr's
``/v1``, its browser loads the page — challenge and all — and the page comes
back as the site's answer. The engines read it as they read any page.

One FlareSolverr session per reading: its browser keeps the site's cookies
between the login and the pages after it. Its browser follows redirects
itself, so a page that ended elsewhere than asked is answered with a
redirect there, and the engines' "sent back to the login page" checks hold.

It fetches pages, not files: a .torrent cannot come through it.
"""

from __future__ import annotations

import secrets
from types import TracebackType
from typing import Any
from urllib.parse import urlsplit

import httpx

from tm.sites import SiteError

__all__ = ["FlareSolverr", "Solved"]

#: How long its browser may take over one page, challenge included.
MAX_TIMEOUT_MS = 60_000


def _cookies_of(request: httpx.Request) -> list[dict[str, str]]:
    out = []
    for part in request.headers.get("cookie", "").split(";"):
        name, _, value = part.strip().partition("=")
        if name:
            out.append({"name": name, "value": value})
    return out


def _same(a: str, b: str) -> bool:
    x, y = urlsplit(a), urlsplit(b)
    return (x.netloc, x.path.rstrip("/") or "/", x.query) == (
        y.netloc,
        y.path.rstrip("/") or "/",
        y.query,
    )


class Solved(httpx.AsyncBaseTransport):
    """Requests for the site, answered through FlareSolverr's browser."""

    def __init__(self, solver: FlareSolverr, session: str) -> None:
        self.solver = solver
        self.session = session

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        await request.aread()
        command: dict[str, Any] = {
            "url": str(request.url),
            "session": self.session,
            "maxTimeout": MAX_TIMEOUT_MS,
            "cookies": _cookies_of(request),
        }
        if request.method == "GET":
            command["cmd"] = "request.get"
        elif request.method == "POST":
            command["cmd"] = "request.post"
            command["postData"] = request.content.decode("utf-8", "replace")
        else:
            raise SiteError(f"FlareSolverr cannot send a {request.method}", "parse")
        solution = await self.solver.call(command)

        # The cookies its browser holds, as the site would have set them.
        headers: list[tuple[str, str]] = [
            ("set-cookie", f"{c['name']}={c.get('value', '')}; Path={c.get('path') or '/'}")
            for c in solution.get("cookies") or []
            if c.get("name")
        ]
        landed = str(solution.get("url") or request.url)
        if not _same(landed, str(request.url)):
            return httpx.Response(302, headers=[*headers, ("location", landed)], request=request)
        kind = (solution.get("headers") or {}).get("content-type", "text/html; charset=utf-8")
        headers.append(("content-type", kind))
        return httpx.Response(
            int(solution.get("status") or 200),
            headers=headers,
            content=str(solution.get("response") or "").encode("utf-8"),
            request=request,
        )


class FlareSolverr:
    """A FlareSolverr at ``url``; ``async with`` opens a browser session
    and gives the transport that goes through it."""

    def __init__(self, url: str, *, transport: httpx.AsyncBaseTransport | None = None) -> None:
        self.url = url.rstrip("/")
        # Longer than the browser's own limit: it answers when it gives up.
        self._http = httpx.AsyncClient(timeout=MAX_TIMEOUT_MS / 1000 + 30, transport=transport)
        self._session = ""

    async def call(self, command: dict[str, Any]) -> dict[str, Any]:
        try:
            response = await self._http.post(f"{self.url}/v1", json=command)
        except httpx.HTTPError as err:
            raise SiteError(f"cannot reach FlareSolverr at {self.url}: {err}", "network") from err
        try:
            body = response.json()
        except ValueError as err:
            raise SiteError(
                f"{self.url} did not answer as FlareSolverr (HTTP {response.status_code})",
                "network",
            ) from err
        if body.get("status") != "ok":
            message = str(body.get("message") or "failed")
            raise SiteError(f"FlareSolverr could not get the page: {message}", "blocked")
        solution = body.get("solution") or {}
        return solution if isinstance(solution, dict) else {}

    async def version(self) -> str:
        """Its version, to check the address answers."""
        try:
            response = await self._http.get(f"{self.url}/")
            body = response.json()
        except (httpx.HTTPError, ValueError) as err:
            raise SiteError(f"no FlareSolverr at {self.url}: {err}", "network") from err
        if "flaresolverr" not in str(body.get("msg", "")).lower():
            raise SiteError(f"{self.url} is not a FlareSolverr", "network")
        return str(body.get("version") or "")

    async def __aenter__(self) -> Solved:
        self._session = f"tm-{secrets.token_hex(6)}"
        await self.call({"cmd": "sessions.create", "session": self._session})
        return Solved(self, self._session)

    async def __aexit__(
        self,
        kind: type[BaseException] | None,
        error: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        try:
            if self._session:
                await self.call({"cmd": "sessions.destroy", "session": self._session})
        except SiteError:
            pass  # its browser closes by itself in time
        finally:
            await self._http.aclose()

    async def aclose(self) -> None:
        await self._http.aclose()
