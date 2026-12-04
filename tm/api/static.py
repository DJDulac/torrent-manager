"""Serving the frontend.

The assets are served byte-for-byte as committed: no bundler, no
transpiler, no build step. They ship as package data, so an installed wheel
needs no checkout beside it.
"""

from __future__ import annotations

import mimetypes
import posixpath
from importlib import resources
from pathlib import Path
from urllib.parse import quote

from fastapi import Request
from fastapi.responses import FileResponse, RedirectResponse, Response

from tm import auth as tm_auth
from tm.api.deps import deps_of
from tm.api.errors import error_response

__all__ = ["APP_ROUTES", "asset_root", "is_app_route", "static_handler"]

#: The paths the single-page application owns. Each is a real URL:
#: /overview, /trackers, /content/<key>. The server serves the same document
#: for all of them and the browser routes from there.
#:
#: It is an allowlist rather than a catch-all fallback on purpose. Serving
#: the app for *any* unmatched path means a typo renders a working-looking
#: page instead of a 404, and a mistyped asset returns HTML with a 200,
#: which is a confusing way to discover a broken deploy.
#:
#: A test keeps this list in step with the frontend's own router.
APP_ROUTES = frozenset(
    {"overview", "torrents", "library", "trackers", "content", "search", "cross-seed", "settings"}
)


def asset_root() -> Path:
    """The directory holding the frontend."""
    return Path(str(resources.files("tm"))) / "web"


def is_app_route(clean: str) -> bool:
    """Whether a cleaned path belongs to the application shell: the root, or
    a known page with an optional resource under it."""
    if clean in ("", "index.html"):
        return True
    return clean.split("/", 1)[0] in APP_ROUTES


def _resolve(root: Path, clean: str) -> Path | None:
    """Resolve a request path inside the asset root, or None.

    The containment check is what stops ``../../etc/passwd`` escaping the
    package, and it is done after resolving symlinks rather than on the
    string.
    """
    if not clean:
        return None
    candidate = (root / clean).resolve()
    try:
        candidate.relative_to(root.resolve())
    except ValueError:
        return None
    return candidate if candidate.is_file() else None


#: The top-level asset directories. index.html refers to them by relative
#: URL, so the base path stays out of the committed HTML.
ASSET_DIRS = ("js/", "css/", "assets/")


def _asset_under_page(clean: str) -> str | None:
    """The canonical path of an asset requested from beneath a page.

    index.html loads ``js/main.js`` and its stylesheets by relative URL, so
    a page opened at /library/video/movies asks for
    /library/video/js/main.js. That is an app route, so it used to get the
    application shell as its script, and the page was blank — on a reload,
    a bookmark, or a link from elsewhere, though never while navigating
    inside the app. The same was true of /content/<key> since the Go build.

    The answer is a redirect, not the file: the router and the API client
    derive the application's base from ``import.meta.url``, and a module's
    URL is where it was finally fetched from. Served in place, main.js
    would believe the app lived at /library/video/ and every API call would
    miss.
    """
    parts = clean.split("/")
    if len(parts) < 3 or parts[0] not in APP_ROUTES:
        return None
    for start in range(1, len(parts) - 1):
        tail = "/".join(parts[start:])
        if tail.startswith(ASSET_DIRS):
            return tail
    return None


def _serve(path: Path) -> FileResponse:
    media_type, _ = mimetypes.guess_type(path.name)
    if path.suffix == ".js":
        # Some systems still map .js to application/javascript, which
        # browsers accept, but modules are pickier about the charset.
        media_type = "text/javascript"
    return FileResponse(
        path,
        media_type=media_type or "application/octet-stream",
        # Nothing is content-hashed, so assets are revalidated rather than
        # cached hard: a redeploy must not serve stale JavaScript.
        headers={"Cache-Control": "no-cache"},
    )


async def static_handler(request: Request) -> Response:
    root = asset_root()
    clean = posixpath.normpath("/" + request.url.path.lstrip("/")).lstrip("/")
    if clean == ".":
        clean = ""

    # An unmatched API path must not fall through to the frontend. A client
    # asking for JSON and getting an HTML 404 has to guess whether the route
    # is wrong or the server is broken.
    if clean.startswith("api/"):
        return error_response(404, "not_found", f"no such endpoint: /{clean}", request)

    # The login page must work without a session, and without JavaScript: a
    # broken script must not lock the operator out of a service they are
    # trying to debug.
    if clean in ("login", "login.html"):
        return _serve(root / "login.html")

    if clean and clean != "index.html":
        found = _resolve(root, clean)
        if found is not None:
            return _serve(found)
        tail = _asset_under_page(clean)
        if tail is not None and _resolve(root, tail) is not None:
            base = deps_of(request).config.server.base_path.rstrip("/")
            return RedirectResponse(f"{base}/{tail}", status_code=302)

    if not is_app_route(clean):
        return Response(status_code=404, content="not found", media_type="text/plain")

    deps = deps_of(request)
    try:
        await deps.auth.authenticate(request.cookies.get(tm_auth.SESSION_COOKIE, ""))
    except Exception:
        # Carry where they were going, so signing in lands them there rather
        # than dumping them on the dashboard.
        base = deps.config.server.base_path.rstrip("/")
        target = f"{base}/login.html"
        requested = request.url.path
        if request.url.query:
            requested += "?" + request.url.query
        if requested:
            target += "?next=" + quote(requested, safe="")
        return RedirectResponse(target, status_code=302)

    return _serve(root / "index.html")
