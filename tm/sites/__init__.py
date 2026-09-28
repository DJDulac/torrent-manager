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
    ENGINE_GAZELLE,
    ENGINE_UNIT3D,
    ENGINE_XBTIT,
    SiteIdentity,
    TrackerAccount,
    TrackerStats,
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


#: What a browser asks for when it loads a page.
ACCEPT = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"


#: What a browser adds when it loads a page itself — a navigation, not a
#: script's request. Web firewalls in front of trackers check for them, and
#: refuse a "browser" without them.
NAVIGATION = {
    "Upgrade-Insecure-Requests": "1",
    "Sec-Fetch-Dest": "document",
    "Sec-Fetch-Mode": "navigate",
    "Sec-Fetch-Site": "same-origin",
    "Sec-Fetch-User": "?1",
}


def headers_for(identity: SiteIdentity | None) -> dict[str, str]:
    """The headers every request to a site carries. Presenting as a
    browser, tm sends what that browser would, not just its name."""
    out = {"User-Agent": USER_AGENT, "Accept": ACCEPT}
    if identity is not None:
        if identity.user_agent:
            out["User-Agent"] = identity.user_agent
            if identity.user_agent.startswith("Mozilla/"):
                out.update(NAVIGATION)
        if identity.accept_language:
            out["Accept-Language"] = identity.accept_language
    return out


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
    hooks: dict[str, list] = {}
    if trace is not None:

        async def record(response: httpx.Response) -> None:
            await response.aread()
            trace.append((str(response.url), response.status_code, response.text))

        hooks["response"] = [record]
    return httpx.AsyncClient(
        base_url=account.base_url,
        headers=headers_for(identity),
        cookies=cookies or {},
        timeout=TIMEOUT,
        transport=transport,
        event_hooks=hooks,
    )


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
    from tm.sites import gazelle, unit3d, xbtit

    try:
        if account.engine == ENGINE_GAZELLE:
            return await gazelle.read(account, transport=transport, trace=trace, identity=identity)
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
