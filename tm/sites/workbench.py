"""The workbench: building a recipe for a tracker on no known software, by
trying each part of it on the site.

Load a page and see what tm sees — where it landed, whether it is logged
in, its forms, the "label: value" pairs on it. Try a login and see whether
it took. Run a whole recipe and see what each page and each figure did.
Nothing is recorded: the account and its recipe are saved separately.

A workbench session per tracker keeps the cookies a login got, half an
hour, so a page can be tried logged in without logging in again.

Everything shown is the tracker's own pages, to the account's owner; still,
long tokens — passkeys, RSS keys — are masked in what goes to the browser.
"""

from __future__ import annotations

import re
import time
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any

import httpx

from tm.models import AUTH_COOKIE, Recipe, RecipeLogin, TrackerAccount
from tm.sites import SiteError, client, cookie_dict, cookie_header, custom, http_error
from tm.sites.html import forms, page_text
from tm.sites.labels import candidates

if TYPE_CHECKING:
    from tm.sites.worker import SiteStats

__all__ = ["Workbench", "mask"]

SESSION_TTL = 30 * 60
#: How much of a page's text goes back to be looked at.
EXCERPT = 6000

# A run of letters and digits long enough to be a key: a passkey, an RSS
# key, a session id. It must hold both, so a long word is left alone.
_TOKEN = re.compile(r"(?=[A-Za-z0-9+/_=-]*\d)(?=[A-Za-z0-9+/_=-]*[A-Za-z])[A-Za-z0-9+/_=-]{24,}")
_TITLE = re.compile(r"<title[^>]*>(.*?)</title>", re.IGNORECASE | re.DOTALL)


def mask(text: str) -> str:
    """Long tokens cut to their first four characters."""
    return _TOKEN.sub(lambda m: f"{m.group(0)[:4]}…", text)


@dataclass(slots=True)
class _Session:
    cookies: dict[str, str] = field(default_factory=dict)
    at: float = 0.0


def _view(response: httpx.Response, marker: str) -> dict[str, Any]:
    """What tm sees on a page, masked."""
    html = response.text
    title = _TITLE.search(html[:20000])
    found, captcha = forms(html)
    text = page_text(html)
    return {
        "url": mask(str(response.request.url)),
        "final_url": mask(str(response.url)),
        "status": response.status_code,
        "title": mask(" ".join(title.group(1).split())[:160]) if title else "",
        "logged_in": (marker or "logout").lower() in html.lower(),
        "captcha": captcha,
        "forms": [
            {
                "index": i,
                "action": mask(f.action),
                "fields": [
                    {
                        "name": name,
                        "kind": "password"
                        if name in f.passwords
                        else "text"
                        if name in f.texts
                        else "other",
                        # What the form already holds; a password field's
                        # value is never shown.
                        "value": "" if name in f.passwords else mask(value)[:60],
                    }
                    for name, value in f.fields.items()
                ],
                "passwords": f.passwords,
                "texts": f.texts,
            }
            for i, f in enumerate(found)
        ],
        "candidates": [
            {**c.as_json(), "label": mask(c.label), "value": mask(c.value)}
            for c in candidates(text)
        ],
        "text": mask(text[:EXCERPT]),
        "raw": mask(html[: EXCERPT * 4]),
    }


class Workbench:
    """Held by :class:`tm.sites.worker.SiteStats`: its transport, its
    FlareSolverr routing, its store."""

    def __init__(self, sites: SiteStats) -> None:
        self.sites = sites
        self._sessions: dict[int, _Session] = {}

    def _session(self, tracker_id: int) -> _Session:
        cutoff = time.monotonic() - SESSION_TTL
        for key in [k for k, s in self._sessions.items() if s.at < cutoff]:
            del self._sessions[key]
        session = self._sessions.setdefault(tracker_id, _Session())
        session.at = time.monotonic()
        return session

    async def page(
        self, tracker_id: int, account: TrackerAccount, url: str, marker: str, *, logged_in: bool
    ) -> dict[str, Any]:
        """Load a page — logged in with the workbench's session or the
        pasted cookie, or as a stranger — and say what tm sees on it."""
        cookies: dict[str, str] = {}
        if logged_in:
            cookies = (
                cookie_header(account.secret)
                if account.auth == AUTH_COOKIE
                else self._session(tracker_id).cookies
            )
        async with (
            self.sites.route(account) as (transport, identity),
            client(account, transport=transport, cookies=cookies, identity=identity) as http,
        ):
            try:
                response = await http.get(url, follow_redirects=True)
            except httpx.HTTPError as err:
                raise SiteError(f"cannot reach {url}: {err}", "network") from err
            view = _view(response, marker)
            if response.status_code >= 400:
                view["error"] = str(http_error(response, "the page"))
            return view

    async def login(
        self, tracker_id: int, account: TrackerAccount, login: RecipeLogin, marker: str
    ) -> dict[str, Any]:
        """Try a login as the recipe would, and keep its cookies for the
        pages tried after it."""
        recipe = Recipe(login=login, logged_in=marker)
        session = self._session(tracker_id)
        async with (
            self.sites.route(account) as (transport, identity),
            client(account, transport=transport, identity=identity) as http,
        ):
            try:
                await custom._login(http, account, recipe, self.sites.login_delay)
            except SiteError as err:
                return {"logged_in": False, "error": mask(str(err)), "reason": err.reason}
            except httpx.HTTPError as err:
                return {"logged_in": False, "error": f"cannot reach the site: {err}"}
            session.cookies = cookie_dict(http.cookies)
            return {"logged_in": True, "cookies": sorted(session.cookies)}

    async def explain(self, account: TrackerAccount, recipe: Recipe) -> dict[str, Any]:
        """Run the whole recipe afresh and say what each part did."""
        async with self.sites.route(account) as (transport, identity):
            report = await custom.explain(
                account,
                recipe,
                transport=transport,
                login_delay=self.sites.login_delay,
                identity=identity,
            )
        out = report.as_json()
        for step in out["steps"]:
            step["url"] = mask(step["url"])
            step["final_url"] = mask(step["final_url"])
            step["error"] = mask(step["error"])
            step["captures"] = {k: mask(v) for k, v in step["captures"].items()}
        out["error"] = mask(out["error"])
        return out
