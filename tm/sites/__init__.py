"""Reading your own stats on a tracker's site: ratio, upload, buffer, bonus
points, seeding counts.

One module per site engine — Gazelle, UNIT3D — each turning an account
(where, how to log in, the secret) into a reading. Nothing here stores
anything: :mod:`tm.sites.worker` does, through the store. See
docs/trackers.md.
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field

import httpx

from tm import __version__
from tm.models import (
    ENGINE_CUSTOM,
    ENGINE_GAZELLE,
    ENGINE_MAM,
    ENGINE_UNIT3D,
    ENGINE_XBTIT,
    SiteIdentity,
    TrackerAccount,
    TrackerStats,
    header_lines,
)

__all__ = [
    "LOGIN_DELAY",
    "USER_AGENT",
    "Reading",
    "SiteError",
    "Trace",
    "parse_number",
    "parse_size",
    "read_stats",
]

USER_AGENT = f"torrent-manager/{__version__}"
TIMEOUT = 30.0
#: How long a login form is left before it is submitted. Anti-bot checks
#: (UNIT3D's honeypot) refuse a form sent back faster than a person could
#: have filled it in — silently, by showing the login page again.
LOGIN_DELAY = 3.0

#: Every response a read fetched, redirects included: (url, status, body).
#: Request bodies — where the password goes — are never recorded.
Trace = list[tuple[str, int, str]]


class SiteError(Exception):
    """Reading a site failed. ``reason`` says what to do about it:

    - ``auth``: the credentials were refused, or the session ended;
    - ``captcha`` / ``two_factor``: the login needs a person — use another
      way of logging in;
    - ``blocked``: a bot check in front of the site (Cloudflare,
      DDoS-Guard) refused tm — a browser's cookie and identity may pass;
    - ``parse``: the page did not have the stats where this engine keeps
      them — the wrong engine, or a changed site;
    - ``network`` / ``http``: the site could not be reached, or answered
      with an error.
    """

    def __init__(self, message: str, reason: str) -> None:
        super().__init__(message)
        self.reason = reason


@dataclass(slots=True)
class Reading:
    stats: TrackerStats
    # The cookies to keep for next time; None leaves the saved ones as
    # they are.
    session: dict[str, str] | None = field(default=None)


_UNITS = {
    "b": 0,
    "k": 1,
    "kb": 1,
    "kib": 1,
    "m": 2,
    "mb": 2,
    "mib": 2,
    "g": 3,
    "gb": 3,
    "gib": 3,
    "t": 4,
    "tb": 4,
    "tib": 4,
    "p": 5,
    "pb": 5,
    "pib": 5,
    "e": 6,
    "eb": 6,
    "eib": 6,
    # Octets: French sites' B.
    "o": 0,
    "bytes": 0,
    "byte": 0,
    "octets": 0,
    "octet": 0,
    "ko": 1,
    "kio": 1,
    "mo": 2,
    "mio": 2,
    "go": 3,
    "gio": 3,
    "to": 4,
    "tio": 4,
    "po": 5,
    "pio": 5,
}
# The unit in B (1.2 GiB, 512 MB) or in octets, as French sites write it
# (1,2 Go, 512 Mo).
_SIZE = re.compile(
    r"(-?\d[\d.,\s\u00a0\u202f]*)\s*([kmgtpe]?i?[bo]|bytes?|octets?)(?![a-z])", re.IGNORECASE
)


def parse_number(text: str) -> float | None:
    """A number as a site prints it: 1,234.56 or 1 234,56 or 1234."""
    value = re.sub(r"[\s  ]", "", text or "")
    match = re.search(r"-?[\d.,]*\d", value)
    if not match:
        return None
    value = match.group(0)
    if "," in value and "." in value:
        # The last separator is the decimal one.
        if value.rfind(",") > value.rfind("."):
            value = value.replace(".", "").replace(",", ".")
        else:
            value = value.replace(",", "")
    elif "," in value:
        whole, _, fraction = value.rpartition(",")
        value = (
            f"{whole.replace(',', '')}.{fraction}" if len(fraction) != 3 else value.replace(",", "")
        )
    try:
        return float(value)
    except ValueError:
        return None


def parse_size(text: str) -> int | None:
    """Bytes from "1.23 TiB", "512 GB" or "0 B" — in 1024s, as the engines
    count, whatever the unit's spelling."""
    match = _SIZE.search(text or "")
    if not match:
        return None
    number = parse_number(match.group(1))
    unit = match.group(2).lower() or "b"
    if number is None or unit not in _UNITS:
        return None
    return round(number * 1024 ** _UNITS[unit])


#: Browsers to present as, for a tracker that wants one in particular:
#: current releases on Windows, the most common. Copying your own browser's
#: is better still — it is the one that made your cookies.
PRESETS = {
    "firefox": "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:154.0) Gecko/20100101 Firefox/154.0",
    "chrome": (
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
        "(KHTML, like Gecko) Chrome/152.0.0.0 Safari/537.36"
    ),
}

#: What a browser asks for when it loads a page.
ACCEPT = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"


#: What a browser adds when it loads a page itself — a navigation, not a
#: script's request. Web firewalls in front of trackers check for them, and
#: refuse a "browser" without them. Sec-Fetch-Site is set per request.
NAVIGATION = {
    "Upgrade-Insecure-Requests": "1",
    "Sec-Fetch-Dest": "document",
    "Sec-Fetch-Mode": "navigate",
    "Sec-Fetch-Site": "none",
    "Sec-Fetch-User": "?1",
}
CHROME_ACCEPT = (
    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,"
    "image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"
)
#: What tm can decode. A browser also claims br and zstd; a server that
#: took it at its word would send pages tm cannot read.
ENCODINGS = "gzip, deflate"


def browser_family(user_agent: str) -> str:
    """firefox, chrome (Edge included), safari, or other for a browser's
    User-Agent; '' for tm's own or a program's."""
    if not user_agent.startswith("Mozilla/"):
        return ""
    if "Firefox/" in user_agent and "Seamonkey" not in user_agent:
        return "firefox"
    # Chrome and Firefox on iOS are Safari underneath, without client hints.
    if "CriOS/" in user_agent or "FxiOS/" in user_agent:
        return "safari"
    if "Chrome/" in user_agent:
        return "chrome"
    if "Safari/" in user_agent:
        return "safari"
    return "other"


def client_hints(user_agent: str) -> dict[str, str]:
    """The sec-ch-ua headers a Chromium browser sends, agreeing with its
    User-Agent: brand and major version, mobile or not, platform."""
    chrome = re.search(r"Chrome/(\d+)", user_agent)
    edge = re.search(r"Edg/(\d+)", user_agent)
    major = chrome.group(1) if chrome else "0"
    brands = [("Not?A_Brand", "99"), ("Chromium", major)]
    brands.append(("Microsoft Edge", edge.group(1)) if edge else ("Google Chrome", major))
    platform = (
        "Android"
        if "Android" in user_agent
        else "Windows"
        if "Windows" in user_agent
        else "Chrome OS"
        if "CrOS" in user_agent
        else "macOS"
        if "Mac OS X" in user_agent
        else "Linux"
    )
    return {
        "sec-ch-ua": ", ".join(f'"{b}";v="{v}"' for b, v in brands),
        "sec-ch-ua-mobile": "?1" if "Mobile" in user_agent else "?0",
        "sec-ch-ua-platform": f'"{platform}"',
    }


def headers_for(identity: SiteIdentity | None) -> dict[str, str]:
    """The headers every request to a site carries, in the order they are
    sent. Presenting as a browser, tm sends what that browser sends when it
    loads a page — its own set, in its own order — not just its name. Your
    extra headers come last, and replace any they name."""
    identity = identity or SiteIdentity()
    agent = identity.user_agent or USER_AGENT
    language = {"Accept-Language": identity.accept_language} if identity.accept_language else {}
    family = browser_family(agent)
    nav = NAVIGATION
    out: dict[str, str]
    if family == "firefox":
        out = {
            "User-Agent": agent,
            "Accept": ACCEPT,
            **language,
            "Accept-Encoding": ENCODINGS,
            **nav,
            "Priority": "u=0, i",
        }
    elif family == "chrome":
        out = {
            **client_hints(agent),
            "Upgrade-Insecure-Requests": "1",
            "User-Agent": agent,
            "Accept": CHROME_ACCEPT,
            "Sec-Fetch-Site": nav["Sec-Fetch-Site"],
            "Sec-Fetch-Mode": "navigate",
            "Sec-Fetch-User": "?1",
            "Sec-Fetch-Dest": "document",
            "Accept-Encoding": ENCODINGS,
            **language,
            "Priority": "u=0, i",
        }
    elif family == "safari":
        out = {
            "Accept": ACCEPT,
            "Sec-Fetch-Site": nav["Sec-Fetch-Site"],
            "Sec-Fetch-Dest": "document",
            **language,
            "Sec-Fetch-Mode": "navigate",
            "User-Agent": agent,
            "Accept-Encoding": ENCODINGS,
            "Priority": "u=0, i",
        }
    elif family == "other":
        out = {
            "User-Agent": agent,
            "Accept": ACCEPT,
            **language,
            "Accept-Encoding": ENCODINGS,
            **nav,
        }
    else:
        out = {"User-Agent": agent, "Accept": ACCEPT, **language}
    for name, value in header_lines(identity.extra_headers):
        for key in [k for k in out if k.lower() == name.lower()]:
            del out[key]
        out[name] = value
    return out


def _origin(url: httpx.URL) -> str:
    port = f":{url.port}" if url.port else ""
    return f"{url.scheme}://{url.host}{port}"


_TITLE = re.compile(r"<title[^>]*>(.*?)</title>", re.IGNORECASE | re.DOTALL)


def http_error(response: httpx.Response, what: str) -> SiteError:
    """A refused request, said with who refused it: a bot check in front of
    the site is named, with what can still work; otherwise the page's
    title."""
    status = f"{what} answered HTTP {response.status_code}"
    server = response.headers.get("server", "").lower()
    head = response.text[:4000].lower() if response.content else ""
    if (
        "cloudflare" in server
        or "cf-ray" in response.headers
        or "cf-chl" in head
        or ("just a moment" in head and "challenge" in head)
    ):
        return SiteError(
            f"{status}: the site is behind Cloudflare's bot check, which tm cannot pass "
            "itself. Send this tracker through FlareSolverr (its Site account), or log in "
            "with a session cookie copied from your browser, cf_clearance included, with "
            "the browser identity set to that browser",
            "blocked",
        )
    if "ddos-guard" in server or "ddos-guard" in head:
        return SiteError(
            f"{status}: the site is behind DDoS-Guard's bot check, which tm cannot pass. "
            "Log in with a session cookie copied from your browser, and its identity",
            "blocked",
        )
    title = _TITLE.search(response.text[:20000]) if response.content else None
    detail = " ".join(title.group(1).split())[:120] if title else ""
    return SiteError(f"{status}: {detail}" if detail else status, "http")


def client(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    cookies: dict[str, str] | None = None,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> httpx.AsyncClient:
    hooks: dict[str, list] = {"request": [], "response": []}
    if trace is not None:

        async def record(response: httpx.Response) -> None:
            await response.aread()
            trace.append((str(response.url), response.status_code, response.text))

        hooks["response"].append(record)

    headers = headers_for(identity)
    if identity is not None and browser_family(identity.user_agent):
        # Browsing, as a browser would: the first page opened directly, each
        # next one from the last — its Referer, same-origin or cross-site —
        # and a form posted from the page it is on, with its Origin.
        page: list[httpx.URL] = []
        rank = {name.lower(): i for i, name in enumerate(headers)}

        async def navigate(request: httpx.Request) -> None:
            last = page[-1] if page else None
            if "sec-fetch-site" in request.headers:
                request.headers["Sec-Fetch-Site"] = (
                    "none"
                    if last is None
                    else "same-origin"
                    if _origin(last) == _origin(request.url)
                    else "cross-site"
                )
            if last is not None and "referer" not in request.headers:
                request.headers["Referer"] = str(last)
            if request.method == "POST":
                request.headers.setdefault("Origin", _origin(last or request.url))
            else:
                request.headers.pop("Origin", None)
            # In the browser's order, after the Host; what the request adds
            # — Referer, Origin, Cookie, a form's type — after its own.
            request.headers = httpx.Headers(
                sorted(
                    request.headers.raw,
                    key=lambda h: -1 if h[0] == b"Host" else rank.get(h[0].decode().lower(), 99),
                )
            )

        async def arrived(response: httpx.Response) -> None:
            if not response.is_redirect:
                page.append(response.url)

        hooks["request"].append(navigate)
        hooks["response"].append(arrived)

    http = httpx.AsyncClient(
        base_url=account.base_url,
        cookies=cookies or {},
        timeout=TIMEOUT,
        transport=transport,
        event_hooks=hooks,
    )
    http.headers.update(headers)
    return http


def cookie_header(text: str) -> dict[str, str]:
    """A Cookie header copied from a browser — "a=1; b=2", with or without
    "Cookie:" — as a dict."""
    value = text.strip()
    if value.lower().startswith("cookie:"):
        value = value[7:].strip()
    out = {}
    for part in value.split(";"):
        name, _, cookie = part.strip().partition("=")
        if name and cookie:
            out[name.strip()] = cookie.strip()
    if not out:
        raise SiteError("paste the whole Cookie header: name=value; name=value", "auth")
    return out


def cookie_dict(jar: httpx.Cookies) -> dict[str, str]:
    return {cookie.name: cookie.value for cookie in jar.jar if cookie.value is not None}


async def read_stats(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    login_delay: float = LOGIN_DELAY,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> Reading:
    """Log in as the account says and read the stats, presenting as
    ``identity``. ``trace``, when given, collects every response, to see
    what a site answered."""
    from tm.sites import custom, gazelle, mam, unit3d, xbtit

    try:
        if account.engine == ENGINE_GAZELLE:
            return await gazelle.read(account, transport=transport, trace=trace, identity=identity)
        if account.engine == ENGINE_MAM:
            return await mam.read(account, transport=transport, trace=trace, identity=identity)
        if account.engine == ENGINE_CUSTOM:
            return await custom.read(
                account,
                transport=transport,
                login_delay=login_delay,
                trace=trace,
                identity=identity,
            )
        if account.engine == ENGINE_XBTIT:
            return await xbtit.read(
                account,
                transport=transport,
                login_delay=login_delay,
                trace=trace,
                identity=identity,
            )
        if account.engine == ENGINE_UNIT3D:
            return await unit3d.read(
                account,
                transport=transport,
                login_delay=login_delay,
                trace=trace,
                identity=identity,
            )
    except httpx.TimeoutException as err:
        raise SiteError(f"{account.base_url} did not answer in time", "network") from err
    except httpx.TransportError as err:
        raise SiteError(f"cannot reach {account.base_url}: {err}", "network") from err
    raise SiteError(f"unknown engine {account.engine!r}", "parse")
