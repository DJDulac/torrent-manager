"""Gazelle (Orpheus, Redacted and their kin): the JSON API at ajax.php.

``ajax.php?action=index`` answers with your upload, download, ratio,
required ratio and class; ``action=user`` adds the seeding and leeching
counts, unless your paranoia settings hide them. It is reached with an API
key in the Authorization header — the supported way — or with the session
a login.php login returns.

Gazelle has no hit-and-run count; bonus points are read where the fork
reports them.
"""

from __future__ import annotations

from typing import Any

import httpx

from tm.models import AUTH_API_KEY, SiteIdentity, TrackerAccount, TrackerStats
from tm.sites import Reading, SiteError, Trace, client, cookie_dict, parse_number

__all__ = ["read"]


def _float(value: Any) -> float | None:
    if value is None or value == "":
        return None
    if isinstance(value, (int, float)):
        return float(value)
    return parse_number(str(value))


def _int(value: Any) -> int | None:
    number = _float(value)
    return None if number is None else int(number)


class _LoggedOut(Exception):
    """The session is not (or no longer) logged in."""


async def _get(http: httpx.AsyncClient, params: dict[str, str], headers: dict[str, str]) -> Any:
    response = await http.get("/ajax.php", params=params, headers=headers)
    if response.is_redirect or response.status_code in (401, 403):
        # Gazelle sends a logged-out request to login.php.
        raise _LoggedOut
    if response.status_code == 429:
        raise SiteError("the site is rate limiting: try again later", "http")
    if response.status_code >= 400:
        raise SiteError(f"the site answered HTTP {response.status_code}", "http")
    try:
        body = response.json()
    except ValueError as err:
        if "login" in response.text[:2000].lower():
            raise _LoggedOut from err
        raise SiteError("ajax.php did not answer JSON: is this a Gazelle site?", "parse") from err
    if body.get("status") != "success":
        error = str(body.get("error") or "failure")
        if any(w in error.lower() for w in ("credential", "token", "log", "auth")):
            raise _LoggedOut
        raise SiteError(f"the site refused: {error}", "http")
    return body.get("response") or {}


def _stats(index: dict[str, Any], user: dict[str, Any] | None) -> TrackerStats:
    userstats = index.get("userstats") or {}
    uploaded = _int(userstats.get("uploaded"))
    downloaded = _int(userstats.get("downloaded"))
    required = _float(userstats.get("requiredratio"))
    stats = TrackerStats(
        uploaded=uploaded,
        downloaded=downloaded,
        ratio=_float(userstats.get("ratio")),
        required_ratio=required,
        user_class=str(userstats.get("class") or ""),
    )
    for key in ("bonusPoints", "bonus_points", "bonuspoints", "bonus"):
        for source in (userstats, index):
            if source.get(key) is not None:
                stats.bonus = _float(source.get(key))
                break
        if stats.bonus is not None:
            break
    if uploaded is not None and downloaded is not None and required:
        stats.buffer = max(0, int(uploaded / required) - downloaded)
    community = (user or {}).get("community") or {}
    stats.seeding = _int(community.get("seeding"))
    stats.leeching = _int(community.get("leeching"))
    return stats


async def _read(http: httpx.AsyncClient, headers: dict[str, str]) -> TrackerStats:
    index = await _get(http, {"action": "index"}, headers)
    if not index.get("userstats"):
        raise SiteError("ajax.php answered without your stats", "parse")
    user = None
    if index.get("id"):
        try:
            user = await _get(http, {"action": "user", "id": str(index["id"])}, headers)
        except (SiteError, _LoggedOut):
            # The counts are extra; paranoia or a stricter fork may refuse.
            user = None
    return _stats(index, user)


async def _login(http: httpx.AsyncClient, account: TrackerAccount) -> None:
    response = await http.post(
        "/login.php",
        data={"username": account.username, "password": account.secret, "keeplogged": "1"},
    )
    location = response.headers.get("location", "")
    if response.is_redirect and "login" not in location:
        return
    text = response.text.lower()
    if any(w in text for w in ("two-factor", "2fa", "twofa", "authenticator")):
        raise SiteError(
            "the login asks for a two-factor code: use an API key instead", "two_factor"
        )
    if "captcha" in text:
        raise SiteError("the login has a captcha: use an API key instead", "captcha")
    raise SiteError("the username or password was refused", "auth")


async def read(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> Reading:
    if account.auth == AUTH_API_KEY:
        async with client(account, transport=transport, trace=trace, identity=identity) as http:
            try:
                return Reading(await _read(http, {"Authorization": account.secret}))
            except _LoggedOut as err:
                raise SiteError("the API key was refused", "auth") from err

    # A password: reuse the last session while it lasts, log in when not.
    async with client(
        account, transport=transport, cookies=account.session, trace=trace, identity=identity
    ) as http:
        if account.session:
            try:
                return Reading(await _read(http, {}), session=None)
            except _LoggedOut:
                http.cookies.clear()
        await _login(http, account)
        try:
            stats = await _read(http, {})
        except _LoggedOut as err:
            raise SiteError(
                "logged in, but the site still treats the session as logged out", "auth"
            ) from err
        return Reading(stats, session=cookie_dict(http.cookies))
