"""XBTIT (and its xbtitFM fork): the figures a logged-in page prints.

XBTIT has no API and no one layout: themes and languages move things
around. What stays is that the user's figures are labelled text — "Uploaded:
1.2 GB", "Envoyé : 1,2 Go", "Ratio 0.85" — in the user block of the home
page and in the user control panel. So the reader works from the pages'
text: a label, then within a cell or two the value it names. A label with
no value after it (a "Download" menu entry) is not a figure.

Logging in fills in the page's login form — whichever form has a password
field, whatever its fields are called — as a browser would. A login with a
captcha ("security code") cannot be filled in by a program; paste the
session cookie instead.
"""

from __future__ import annotations

import asyncio
import re

import httpx

from tm.models import AUTH_COOKIE, SiteIdentity, TrackerAccount, TrackerStats
from tm.sites import (
    LOGIN_DELAY,
    Reading,
    SiteError,
    Trace,
    client,
    cookie_dict,
    http_error,
    parse_number,
    parse_size,
)
from tm.sites.html import Form, forms, login_message, page_text

__all__ = ["figures", "read"]

#: Where the figures are: the home page's user block, and the control panel.
PAGES = ("/index.php", "/index.php?page=usercp")
LOGIN = "/index.php?page=login"

# Labels, in the languages XBTIT sites mostly speak: English, French,
# Italian. Word-bounded, and each must be followed by its value.
_LABELS = {
    "uploaded": r"uploaded|upload|ul|envoy[ée]s?|upload[ée]s?|partag[ée]s?|caricat[oi]|inviat[oi]",
    "downloaded": r"downloaded|download|dl|t[ée]l[ée]charg[ée]s?|re[çc]us?|scaricat[oi]",
    "ratio": r"share ratio|ratio|rapporto",
    "bonus": r"seed ?bonus|bonus points?|points? (?:de )?bonus|bonus|seedbonus",
    "seeding": r"seeding|en seed|in seed|seeds?",
    "leeching": r"leeching|en leech|in leech|leechs?",
}
# Between a label and its value: a colon, the cell boundary, spaces.
_GAP = r"[\s|:=]{0,12}"
_SIZE_VALUE = r"(\d[\d.,\s ]*\s*(?:[kmgtpe]?i?[bo]|bytes?|octets?))(?![a-z])"
_NUMBER_VALUE = r"(\d[\d.,\s ]*\d|\d)"
_RATIO_VALUE = r"(\d+(?:[.,]\d+)?|∞|inf\w*)"

_FIELDS = {
    "uploaded": _SIZE_VALUE,
    "downloaded": _SIZE_VALUE,
    "ratio": _RATIO_VALUE,
    "bonus": _NUMBER_VALUE,
    "seeding": _NUMBER_VALUE,
    "leeching": _NUMBER_VALUE,
}
_PATTERNS = {
    key: re.compile(rf"(?<![\w-])(?:{_LABELS[key]})(?![\w-]){_GAP}{value}", re.IGNORECASE)
    for key, value in _FIELDS.items()
}

# XBTIT's own wording for a refused login, in its three languages.
_REFUSED = re.compile(
    r"((?:wrong|bad|invalid|incorrect)[^<>\"'|]{0,40}(?:user ?name|password|login)[^<>\"'|]*"
    r"|(?:mauvais|incorrect)[^<>\"'|]{0,40}(?:utilisateur|mot de passe|identifiant)[^<>\"'|]*"
    r"|mot de passe (?:incorrect|erron[ée])[^<>\"'|]*"
    r"|(?:nome utente|password)[^<>\"'|]{0,40}(?:errat|sbagliat)[^<>\"'|]*"
    r"|[^<>\"'|]*\b(?:banned|disabled|banni|d[ée]sactiv[ée]|bannato)\b[^<>\"'|]*)",
    re.IGNORECASE,
)


# A site-wide figure — the tracker's statistics block — is never yours.
_SITE_WIDE = re.compile(r"(?:total|totale?s?|tracker|site)\W*$", re.IGNORECASE)


def figures(html: str) -> dict[str, str]:
    """{field: the text of its value} found on a page — the first of each
    that is not a site-wide total."""
    text = page_text(html)
    out: dict[str, str] = {}
    for key, pattern in _PATTERNS.items():
        for match in pattern.finditer(text):
            if _SITE_WIDE.search(text[max(0, match.start() - 12) : match.start()]):
                continue
            out[key] = match.group(1).strip()
            break
    return out


def _stats(found: dict[str, str]) -> TrackerStats:
    ratio = found.get("ratio", "")
    stats = TrackerStats(
        uploaded=parse_size(found.get("uploaded", "")),
        downloaded=parse_size(found.get("downloaded", "")),
        ratio=None if not ratio or not ratio[0].isdigit() else parse_number(ratio),
        bonus=parse_number(found.get("bonus", "")),
    )
    for key in ("seeding", "leeching"):
        number = parse_number(found.get(key, ""))
        setattr(stats, key, None if number is None else int(number))
    return stats


def _logged_in(html: str) -> bool:
    return bool(re.search(r"page=logout|logout\.php|[?&]logout\b", html, re.IGNORECASE))


def _login_form(html: str) -> tuple[Form, bool]:
    found, captcha = forms(html)
    candidates = [f for f in found if f.passwords and f.texts]
    if not candidates:
        raise SiteError("the login page has no login form: is this an XBTIT site?", "parse")
    form = next((f for f in candidates if "login" in f.action.lower()), candidates[0])
    # A text field besides the username, with a code image on the page:
    # XBTIT's "security code".
    if len(form.texts) > 1 and re.search(
        r"captcha|security ?code|code de s[ée]curit[ée]|codice", html, re.I
    ):
        captcha = True
    return form, captcha


async def _read(http: httpx.AsyncClient) -> TrackerStats | None:
    """The stats, or None when the session is not logged in."""
    found: dict[str, str] = {}
    for path in PAGES:
        response = await http.get(path, follow_redirects=True)
        if response.status_code >= 400:
            if path == PAGES[0]:
                raise http_error(response, "the site")
            continue
        if path == PAGES[0] and not _logged_in(response.text):
            return None
        # The control panel's figures, where it has them, win.
        found = {**found, **figures(response.text)}
    if not any(k in found for k in ("uploaded", "downloaded", "ratio")):
        raise SiteError(
            "logged in, but no upload, download or ratio on the home page or the control "
            "panel: the theme puts them elsewhere",
            "parse",
        )
    return _stats(found)


async def _login(http: httpx.AsyncClient, account: TrackerAccount, delay: float) -> None:
    page = await http.get(LOGIN, follow_redirects=True)
    if page.status_code >= 400:
        raise http_error(page, "the login page")
    form, captcha = _login_form(page.text)
    if captcha:
        raise SiteError(
            "the login form has a security code: paste a session cookie instead", "captcha"
        )
    fields = dict(form.fields)
    fields[form.texts[0]] = account.username
    fields[form.passwords[0]] = account.secret
    await asyncio.sleep(delay)
    # A browser says which page the form came from; some sites check.
    response = await http.post(
        form.action or LOGIN,
        data=fields,
        headers={"Referer": str(page.url)},
        follow_redirects=True,
    )
    if response.status_code >= 400:
        raise http_error(response, "the login")
    if not _logged_in(response.text):
        message = login_message(response.text, _REFUSED)
        raise SiteError(
            f"the site refused the login: {message}"
            if message
            else "the site sent the login page back without saying why",
            "auth",
        )


def _cookies(text: str) -> dict[str, str]:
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
            cookies=_cookies(account.secret),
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
