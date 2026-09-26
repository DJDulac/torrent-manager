"""UNIT3D: the ratio bar every page shows once logged in.

UNIT3D's API tokens cover torrents, not your account, so the stats are
read from the page: the top bar's ``ratio-bar__uploaded``,
``__downloaded``, ``__ratio``, ``__buffer``, ``__points``, ``__seeding``
and ``__leeching`` items (matched by their title too, for themes that
rename the classes). Active hit-and-run warnings come from your profile.

Logging in is Laravel's form: GET /login for its CSRF token and hidden
fields, POST them back with the username and password. A login form with a
captcha cannot be filled in by a program — for those, paste the session
cookie from a browser where you are logged in.
"""

from __future__ import annotations

import asyncio
import re
from html import unescape
from html.parser import HTMLParser
from urllib.parse import urlsplit

import httpx

from tm.models import AUTH_COOKIE, SiteIdentity, TrackerAccount, TrackerStats
from tm.sites import (
    LOGIN_DELAY,
    Reading,
    SiteError,
    Trace,
    client,
    cookie_dict,
    parse_number,
    parse_size,
)

__all__ = [
    "download",
    "login_message",
    "parse_cookie",
    "parse_login_form",
    "parse_ratio_bar",
    "read",
    "torrent_id",
]

_VOID = {
    "area",
    "base",
    "br",
    "col",
    "embed",
    "hr",
    "img",
    "input",
    "link",
    "meta",
    "source",
    "wbr",
}

# What each item is called in its title, for a theme that renames classes.
_TITLES = {
    "uploaded": ("upload",),
    "downloaded": ("download",),
    "ratio": ("ratio",),
    "buffer": ("buffer",),
    "points": ("bonus", "bon", "points"),
    "seeding": ("seeding",),
    "leeching": ("leeching",),
}


class _RatioBar(HTMLParser):
    """Collects the text of each ratio-bar item, and the profile link."""

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.items: dict[str, str] = {}
        self.profile = ""
        # (tag, the item it is, whether it is inside the ratio bar)
        self._stack: list[tuple[str, str | None, bool]] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        values = dict(attrs)
        classes = (values.get("class") or "").split()
        key = None
        for cls in classes:
            if cls.startswith("ratio-bar__"):
                key = cls.removeprefix("ratio-bar__")
        in_bar = bool(self._stack and self._stack[-1][2]) or any(
            c.endswith("ratio-bar") for c in classes
        )
        title = (values.get("title") or "").lower()
        if key is None and title and in_bar and not any(k for _, k, _ in self._stack):
            key = next((k for k, words in _TITLES.items() if any(w in title for w in words)), None)
        href = values.get("href") or ""
        if tag == "a" and not self.profile:
            match = re.search(r"/users/([^/?#\"]+)/?$", href)
            if match:
                self.profile = unescape(match.group(1))
        if tag in _VOID:
            return
        self._stack.append((tag, key, in_bar))
        if key and key not in self.items:
            self.items[key] = ""

    def handle_endtag(self, tag: str) -> None:
        for i in range(len(self._stack) - 1, -1, -1):
            if self._stack[i][0] == tag:
                del self._stack[i:]
                return

    def handle_data(self, data: str) -> None:
        for _, key, _ in self._stack:
            if key:
                self.items[key] += data


def parse_ratio_bar(html: str) -> tuple[dict[str, str], str]:
    """({item: text}, profile username) from a logged-in page."""
    parser = _RatioBar()
    # Only the bar and the class-carrying ancestors matter; feeding the
    # whole page keeps nesting right.
    parser.feed(html)
    return {k: " ".join(v.split()) for k, v in parser.items.items()}, parser.profile


def stats_from(items: dict[str, str]) -> TrackerStats:
    ratio_text = items.get("ratio", "")
    stats = TrackerStats(
        uploaded=parse_size(items.get("uploaded", "")),
        downloaded=parse_size(items.get("downloaded", "")),
        # "∞" or "INF" with nothing downloaded: no finite ratio.
        ratio=None if re.search(r"∞|inf", ratio_text, re.IGNORECASE) else parse_number(ratio_text),
        buffer=parse_size(items.get("buffer", "")),
        bonus=parse_number(items.get("points", "")),
    )
    seeding = parse_number(items.get("seeding", ""))
    leeching = parse_number(items.get("leeching", ""))
    stats.seeding = None if seeding is None else int(seeding)
    stats.leeching = None if leeching is None else int(leeching)
    return stats


_WARNINGS = re.compile(
    r"(?:active\s+warnings?|hit\s*(?:and|&amp;|&)\s*runs?)\s*(?:</?[^>]+>\s*)*:?\s*(?:</?[^>]+>\s*)*(\d+)",
    re.IGNORECASE,
)


def parse_warnings(html: str) -> int | None:
    """Active hit-and-run warnings on a profile page, where it shows them."""
    match = _WARNINGS.search(html)
    return int(match.group(1)) if match else None


class _LoginForm(HTMLParser):
    """Every form on the page with the fields a browser would submit: each
    named input with its value, checked boxes, selects and textareas —
    including the ones CSS hides. UNIT3D's invisible captcha checks that a
    hidden-by-style text field comes back, empty; its token is bound to the
    session, and to the User-Agent that loaded the form."""

    _SKIP = ("submit", "button", "image", "file", "reset")

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.forms: list[tuple[str, dict[str, str]]] = []
        self._in_form = False
        self.captcha = False
        self._select: str | None = None
        self._select_value: str | None = None
        self._textarea: str | None = None

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        values = {k: v or "" for k, v in attrs}
        classes = values.get("class", "")
        if any(
            m in classes for m in ("g-recaptcha", "h-captcha", "cf-turnstile", "frc-captcha")
        ) or (
            # A visible captcha field. The hidden `_captcha` UNIT3D's stock
            # form carries is a honeypot, sent back as it came.
            tag == "input"
            and "captcha" in values.get("name", "").lower()
            and values.get("type", "text").lower() != "hidden"
        ):
            self.captcha = True
        if tag == "form":
            self._in_form = True
            self.forms.append((values.get("action", ""), {}))
            return
        if not self._in_form:
            return
        fields = self.forms[-1][1]
        name = values.get("name", "")
        kind = values.get("type", "text").lower()
        if tag == "input" and name and kind not in self._SKIP:
            if kind in ("checkbox", "radio"):
                if "checked" in values:
                    fields[name] = values.get("value") or "on"
            else:
                fields[name] = values.get("value", "")
        elif tag == "select" and name:
            self._select, self._select_value = name, None
        elif tag == "option" and self._select is not None:
            if self._select_value is None or "selected" in values:
                self._select_value = values.get("value", "")
        elif tag == "textarea" and name:
            self._textarea = name
            fields[name] = ""

    def handle_data(self, data: str) -> None:
        if self._textarea is not None:
            self.forms[-1][1][self._textarea] += data

    def handle_endtag(self, tag: str) -> None:
        if tag == "form":
            self._in_form = False
        elif tag == "select" and self._select is not None:
            if self._select_value is not None:
                self.forms[-1][1][self._select] = self._select_value
            self._select = None
        elif tag == "textarea":
            self._textarea = None


def parse_login_form(html: str) -> tuple[str, dict[str, str], bool]:
    """(action, hidden fields, has a captcha) of the page's login form."""
    parser = _LoginForm()
    parser.feed(html)
    for action, fields in parser.forms:
        if "_token" in fields and (not action or "login" in action):
            return action, fields, parser.captcha
    raise SiteError("the login page has no login form: is this a UNIT3D site?", "parse")


def parse_cookie(text: str) -> dict[str, str]:
    """A Cookie header copied from a browser — "a=1; b=2" — or a bare
    laravel_session value."""
    value = text.strip()
    if value.lower().startswith("cookie:"):
        value = value[7:].strip()
    if "=" not in value:
        return {"laravel_session": value} if value else {}
    out = {}
    for part in value.split(";"):
        name, _, cookie = part.strip().partition("=")
        if name:
            out[name.strip()] = cookie.strip()
    return out


def _logged_out(response: httpx.Response) -> bool:
    path = urlsplit(str(response.url)).path.rstrip("/")
    return path.endswith("/login") or response.status_code in (401, 419)


async def _read(http: httpx.AsyncClient) -> TrackerStats | None:
    """The stats, or None when the session is not logged in."""
    response = await http.get("/", follow_redirects=True)
    if _logged_out(response):
        return None
    if response.status_code >= 400:
        raise SiteError(f"the site answered HTTP {response.status_code}", "http")
    items, username = parse_ratio_bar(response.text)
    if not items:
        raise SiteError("no ratio bar on the page: logged out, or not a UNIT3D site", "parse")
    stats = stats_from(items)
    if username:
        try:
            profile = await http.get(f"/users/{username}", follow_redirects=True)
            if profile.status_code == 200:
                stats.hit_and_runs = parse_warnings(profile.text)
        except httpx.HTTPError:
            pass
    return stats


class _Messages(HTMLParser):
    """The text of the elements a site shows its errors in."""

    _CLASSES = re.compile(r"alert|error|invalid|danger|toast|flash|notification", re.I)

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.found: list[str] = []
        self._stack: list[tuple[str, bool]] = []

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        if tag in _VOID:
            return
        classes = dict(attrs).get("class") or ""
        inside = bool(self._stack and self._stack[-1][1])
        opens = not inside and bool(self._CLASSES.search(classes))
        if opens:
            self.found.append("")
        self._stack.append((tag, inside or opens))

    def handle_endtag(self, tag: str) -> None:
        for i in range(len(self._stack) - 1, -1, -1):
            if self._stack[i][0] == tag:
                del self._stack[i:]
                return

    def handle_data(self, data: str) -> None:
        if self._stack and self._stack[-1][1]:
            self.found[-1] += data


# What Laravel and UNIT3D say, wherever a theme puts it — a toast in a
# script included.
_KNOWN = re.compile(
    r"(These credentials do not match our records[^<\"']*"
    r"|Too many login attempts[^<\"']*"
    r"|[^<>\"']*\b(?:banned|disabled|not (?:yet )?activated|suspended)\b[^<>\"']*)",
    re.I,
)


def login_message(html: str) -> str:
    """The reason a login page gives for sending the form back, or ''."""
    known = _KNOWN.search(html)
    if known:
        return " ".join(known.group(1).split())[:200]
    parser = _Messages()
    parser.feed(html)
    for text in parser.found:
        cleaned = " ".join(text.split())
        if len(cleaned) >= 8:
            return cleaned[:200]
    return ""


async def _login(http: httpx.AsyncClient, account: TrackerAccount, delay: float) -> None:
    page = await http.get("/login", follow_redirects=True)
    if page.status_code == 404:
        raise SiteError("the site has no /login page: is this a UNIT3D site?", "parse")
    if page.status_code >= 400:
        raise SiteError(f"the login page answered HTTP {page.status_code}", "http")
    action, fields, captcha = parse_login_form(page.text)
    if captcha:
        raise SiteError("the login form has a captcha: paste a session cookie instead", "captcha")
    fields.update(username=account.username, password=account.secret, remember="on")
    # A form sent back at once is refused as a bot's.
    await asyncio.sleep(delay)
    response = await http.post(action or "/login", data=fields, follow_redirects=True)
    path = urlsplit(str(response.url)).path.lower()
    if "two-step" in path or "twostep" in path or "2fa" in path:
        raise SiteError(
            "the login asks for a two-step code: paste a session cookie instead", "two_factor"
        )
    if any(r.status_code == 419 for r in [*response.history, response]):
        raise SiteError(
            "the site rejected the login form as expired (HTTP 419): its session cookie did "
            "not come back. Check that the site address is exactly the one your browser "
            "uses — https, and with or without www",
            "http",
        )
    if _logged_out(response):
        message = login_message(response.text)
        if message:
            raise SiteError(f"the site refused the login: {message}", "auth")
        raise SiteError(
            "the site sent the login form back without saying why — usually its anti-bot "
            f"check rather than the password (tm waited {delay:g}s before submitting). "
            "Try again later, or log in with a session cookie",
            "auth",
        )


async def read(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    login_delay: float = LOGIN_DELAY,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> Reading:
    if account.auth == AUTH_COOKIE:
        async with client(
            account,
            transport=transport,
            cookies=parse_cookie(account.secret),
            trace=trace,
            identity=identity,
        ) as http:
            stats = await _read(http)
            if stats is None:
                raise SiteError(
                    "the session cookie is no longer logged in: paste a fresh one", "auth"
                )
            return Reading(stats)

    async with client(
        account, transport=transport, cookies=account.session, trace=trace, identity=identity
    ) as http:
        if account.session:
            stats = await _read(http)
            if stats is not None:
                return Reading(stats, session=cookie_dict(http.cookies))
            http.cookies.clear()
        await _login(http, account, login_delay)
        stats = await _read(http)
        if stats is None:
            raise SiteError("logged in, but the site still shows the login page", "auth")
        return Reading(stats, session=cookie_dict(http.cookies))


# ── Downloading a .torrent ───────────────────────────────────────────────

_TORRENT_ID = re.compile(r"(?:^|/torrents?/(?:download/)?)(\d+)(?:[/?#.]|$)")


def torrent_id(text: str) -> int:
    """The id in "123", or in a torrent's URL: …/torrents/123."""
    value = text.strip()
    match = re.fullmatch(r"\d+", value) or _TORRENT_ID.search(value)
    if not match:
        raise SiteError(f"{text!r} is not a torrent id or a …/torrents/<id> address", "parse")
    return int(match.group(1) if match.lastindex else match.group(0))


def _is_torrent(response: httpx.Response) -> bool:
    kind = response.headers.get("content-type", "")
    return "bittorrent" in kind or response.content[:1] == b"d"


async def _fetch(http: httpx.AsyncClient, torrent: int) -> bytes | None:
    """The .torrent, or None when the session is not logged in."""
    response = await http.get(f"/torrents/download/{torrent}", follow_redirects=True)
    if _logged_out(response):
        return None
    if response.status_code == 404:
        raise SiteError(f"the site has no torrent {torrent}", "http")
    if response.status_code >= 400:
        raise SiteError(f"the download answered HTTP {response.status_code}", "http")
    if not _is_torrent(response):
        # A page instead of a file: rules to accept, a download ban, a
        # torrent pending moderation. Say what it said.
        message = login_message(response.text)
        raise SiteError(
            f"the site sent a page instead of the .torrent: {message}"
            if message
            else "the site sent a page instead of the .torrent",
            "http",
        )
    return response.content


async def download(
    account: TrackerAccount,
    torrent: int,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    login_delay: float = LOGIN_DELAY,
    identity: SiteIdentity | None = None,
) -> tuple[bytes, dict[str, str] | None]:
    """(.torrent bytes, the session to keep, or None to leave it)."""
    if account.auth == AUTH_COOKIE:
        async with client(
            account, transport=transport, cookies=parse_cookie(account.secret), identity=identity
        ) as http:
            data = await _fetch(http, torrent)
            if data is None:
                raise SiteError(
                    "the session cookie is no longer logged in: paste a fresh one", "auth"
                )
            return data, None

    async with client(
        account, transport=transport, cookies=account.session, identity=identity
    ) as http:
        if account.session:
            data = await _fetch(http, torrent)
            if data is not None:
                return data, cookie_dict(http.cookies)
            http.cookies.clear()
        await _login(http, account, login_delay)
        data = await _fetch(http, torrent)
        if data is None:
            raise SiteError("logged in, but the site still shows the login page", "auth")
        return data, cookie_dict(http.cookies)
