"""MyAnonamouse: its JSON at /jsonLoad.php, reached with a mam_id cookie.

MAM has no password login for programs. Its Preferences → Security page
creates a session for a given IP or ASN, whose ``mam_id`` is pasted here;
a request from anywhere else is refused.

``jsonLoad.php?snatch_summary`` answers with your upload and download in
bytes, ratio, seed bonus and class, and how many torrents you seed and
leech and how many are still to be seeded for the hit-and-run rule. Each
answer also sets a fresh ``mam_id``: it is kept and used next time, and the
pasted one is tried again when it is refused.
"""

from __future__ import annotations

from typing import Any

import httpx

from tm.models import SiteIdentity, TrackerAccount, TrackerStats
from tm.sites import Reading, SiteError, Trace, client, cookie_header, http_error, parse_number

__all__ = ["COOKIE", "mam_cookie", "read"]

COOKIE = "mam_id"
PATH = "/jsonLoad.php"

# The snatch summary's lists, each {"count": N, …}: seeding satisfied or
# not yet, seeding within the hit-and-run window; not seeding and still
# within it — a hit and run unless seeded.
_SEEDING = ("sSat", "seedUnsat", "seedHnr")
_HIT_AND_RUNS = ("inactHnr",)


class _Refused(Exception):
    """The mam_id was not let in."""


def mam_cookie(text: str) -> str:
    """The mam_id in what was pasted: the value alone, ``mam_id=…``, or a
    whole Cookie header."""
    value = text.strip()
    if "=" not in value.rstrip("=") and ";" not in value:
        if not value:
            raise SiteError("paste the mam_id of a session made for this server", "auth")
        return value
    cookies = cookie_header(value)
    if COOKIE not in cookies:
        raise SiteError(f"the pasted cookies have no {COOKIE}", "auth")
    return cookies[COOKIE]


def _count(summary: dict[str, Any], keys: tuple[str, ...]) -> int | None:
    counts = [
        int(entry["count"])
        for key in keys
        if isinstance(entry := summary.get(key), dict) and isinstance(entry.get("count"), int)
    ]
    return sum(counts) if counts else None


def _number(value: Any) -> float | None:
    if isinstance(value, bool) or value is None:
        return None
    if isinstance(value, (int, float)):
        return float(value)
    return parse_number(str(value))


def _stats(body: dict[str, Any]) -> TrackerStats:
    uploaded, downloaded = body.get("uploaded_bytes"), body.get("downloaded_bytes")
    if not isinstance(uploaded, int) or not isinstance(downloaded, int):
        raise SiteError(f"{PATH} answered without your upload and download", "parse")
    # "∞" with nothing downloaded: no ratio to record.
    ratio = _number(body.get("ratio"))
    if ratio is None and downloaded:
        ratio = round(uploaded / downloaded, 2)
    bonus = _number(body.get("seedbonus"))
    summary = body.get("snatch_summary")
    summary = summary if isinstance(summary, dict) else {}
    leeching = summary.get("leeching")
    return TrackerStats(
        uploaded=uploaded,
        downloaded=downloaded,
        ratio=ratio,
        bonus=bonus,
        user_class=str(body.get("classname") or ""),
        seeding=_count(summary, _SEEDING),
        leeching=leeching["count"]
        if isinstance(leeching, dict) and isinstance(leeching.get("count"), int)
        else None,
        hit_and_runs=_count(summary, _HIT_AND_RUNS),
    )


async def _load(
    account: TrackerAccount,
    mam_id: str,
    transport: httpx.AsyncBaseTransport | None,
    trace: Trace | None,
    identity: SiteIdentity | None,
) -> tuple[TrackerStats, str]:
    """The stats, and the mam_id the answer set (the one sent if none)."""
    async with client(
        account, transport=transport, cookies={COOKIE: mam_id}, trace=trace, identity=identity
    ) as http:
        response = await http.get(PATH, params={"snatch_summary": ""})
    if response.is_redirect or response.status_code in (401, 403):
        raise _Refused
    if response.status_code >= 400:
        raise http_error(response, PATH)
    try:
        body = response.json()
    except ValueError as err:
        raise SiteError(f"{PATH} did not answer JSON: is this MyAnonamouse?", "parse") from err
    if not isinstance(body, dict):
        raise SiteError(f"{PATH} answered without your stats", "parse")
    if "uploaded_bytes" not in body and body.get("error"):
        raise _Refused
    return _stats(body), response.cookies.get(COOKIE) or mam_id


async def read(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> Reading:
    pasted = mam_cookie(account.secret)
    kept = account.session.get(COOKIE, "")
    for mam_id in dict.fromkeys(m for m in (kept, pasted) if m):
        try:
            stats, fresh = await _load(account, mam_id, transport, trace, identity)
        except _Refused:
            continue
        return Reading(stats, session={COOKIE: fresh})
    raise SiteError(
        f"the {COOKIE} was refused. MAM lets a session in only from the IP (or ASN) it was "
        "made for: in Preferences → Security, make one for the IP tm reaches MAM from, and "
        "paste its mam_id",
        "auth",
    )
