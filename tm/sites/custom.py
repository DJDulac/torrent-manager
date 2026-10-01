"""The recipe engine: a tracker on no known software, read the way its
recipe says — built in the workbench, see :mod:`tm.sites.workbench`.

A recipe logs in with a form it names (or a pasted cookie), reads pages in
order — each may use {username} and whatever an earlier page captured — and
takes each figure from a page: the value after a label, or a regex's first
group. :func:`explain` runs the same steps and says what each did, for the
workbench's "test the recipe".
"""

from __future__ import annotations

import asyncio
import re
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import quote

import httpx

from tm.models import (
    AUTH_COOKIE,
    FIGURES,
    RULE_LABEL,
    Recipe,
    SiteIdentity,
    TrackerAccount,
    TrackerStats,
)
from tm.sites import (
    LOGIN_DELAY,
    Reading,
    SiteError,
    Trace,
    client,
    cookie_dict,
    cookie_header,
    http_error,
)
from tm.sites.html import forms, login_message, page_text
from tm.sites.labels import parse_value, value_after

__all__ = ["Report", "explain", "read"]

#: Without them a reading says nothing worth keeping.
CORE = ("uploaded", "downloaded", "ratio")

_VARIABLE = re.compile(r"\{([a-z_][a-z0-9_]*)\}")


@dataclass(slots=True)
class StepReport:
    url: str = ""
    status: int = 0
    final_url: str = ""
    logged_in: bool = False
    captures: dict[str, str] = field(default_factory=dict)
    error: str = ""

    def as_json(self) -> dict[str, Any]:
        return {
            "url": self.url,
            "status": self.status,
            "final_url": self.final_url,
            "logged_in": self.logged_in,
            "captures": self.captures,
            "error": self.error,
        }


@dataclass(slots=True)
class FieldReport:
    figure: str
    matched: str | None = None
    value: float | int | None = None
    error: str = ""

    def as_json(self) -> dict[str, Any]:
        return {
            "figure": self.figure,
            "matched": self.matched,
            "value": self.value,
            "error": self.error,
        }


@dataclass(slots=True)
class Report:
    """What a recipe did, step by step and figure by figure."""

    login: str = ""
    steps: list[StepReport] = field(default_factory=list)
    fields: list[FieldReport] = field(default_factory=list)
    stats: TrackerStats | None = None
    error: str = ""

    def as_json(self) -> dict[str, Any]:
        return {
            "login": self.login,
            "steps": [s.as_json() for s in self.steps],
            "fields": [f.as_json() for f in self.fields],
            "stats": self.stats.model_dump() if self.stats else None,
            "error": self.error,
        }


def _logged_in(html: str, marker: str) -> bool:
    return (marker or "logout").lower() in html.lower()


def _address(template: str, variables: dict[str, str]) -> str:
    """A step's URL with its {variables} filled in, URL-encoded."""

    def fill(match: re.Match[str]) -> str:
        name = match.group(1)
        if name not in variables:
            raise SiteError(f"it uses {{{name}}}, which no earlier page captured", "parse")
        return quote(variables[name], safe="")

    return _VARIABLE.sub(fill, template.strip())


async def _login(
    http: httpx.AsyncClient, account: TrackerAccount, recipe: Recipe, delay: float
) -> str:
    """Log in as the recipe says; the landing page's HTML."""
    login = recipe.login
    if login is None:
        raise SiteError("the recipe has no login: log in with a cookie instead", "parse")
    page = await http.get(login.url, follow_redirects=True)
    if page.status_code >= 400:
        raise http_error(page, "the login page")
    found, captcha = forms(page.text)
    if not 0 <= login.form < len(found):
        raise SiteError(
            f"the login page has {len(found)} form(s), not a form {login.form + 1}", "parse"
        )
    if captcha:
        raise SiteError("the login form has a captcha: log in with a cookie instead", "captcha")
    form = found[login.form]
    fields = dict(form.fields)
    fields[login.username_field] = account.username
    fields[login.password_field] = account.secret
    await asyncio.sleep(delay)
    response = await http.post(
        form.action or login.url,
        data=fields,
        headers={"Referer": str(page.url)},
        follow_redirects=True,
    )
    if response.status_code >= 400:
        raise http_error(response, "the login")
    if not _logged_in(response.text, recipe.logged_in):
        message = login_message(response.text)
        raise SiteError(
            f"the site refused the login: {message}"
            if message
            else f"after logging in, no page shows {recipe.logged_in!r}: the login did not take, "
            "or the recipe's logged-in text is wrong",
            "auth",
        )
    return response.text


async def _pages(
    http: httpx.AsyncClient, account: TrackerAccount, recipe: Recipe, report: Report
) -> list[str] | None:
    """Every step's page, in order; None when the first shows the session
    is not logged in."""
    variables = {"username": account.username}
    pages: list[str] = []
    for number, step in enumerate(recipe.steps, 1):
        entry = StepReport(url=step.url)
        report.steps.append(entry)
        try:
            entry.url = _address(step.url, variables)
        except SiteError as err:
            entry.error = f"page {number}: {err}"
            pages.append("")
            continue
        response = await http.get(entry.url, follow_redirects=True)
        entry.status, entry.final_url = response.status_code, str(response.url)
        if response.status_code >= 400:
            entry.error = str(http_error(response, f"page {number}"))
            pages.append("")
            continue
        entry.logged_in = _logged_in(response.text, recipe.logged_in)
        if number == 1 and not entry.logged_in:
            return None
        for name, pattern in step.captures.items():
            match = re.search(pattern, response.text, re.IGNORECASE)
            if match:
                variables[name] = entry.captures[name] = match.group(1)
            else:
                entry.error = entry.error or f"page {number}: nothing for {name!r} to capture"
        pages.append(page_text(response.text))
    return pages


def _figures(recipe: Recipe, pages: list[str], report: Report) -> TrackerStats:
    stats = TrackerStats()
    for figure, rule in recipe.fields.items():
        entry = FieldReport(figure=figure)
        report.fields.append(entry)
        text = pages[rule.step] if rule.step < len(pages) else ""
        if not text:
            entry.error = f"page {rule.step + 1} was not read"
            continue
        kind = FIGURES[figure]
        if rule.kind == RULE_LABEL:
            entry.matched = value_after(text, rule.pattern, kind, literal=True)
        else:
            match = re.search(rule.pattern, text, re.IGNORECASE)
            entry.matched = match.group(1).strip() if match else None
        if entry.matched is None:
            entry.error = f"{rule.pattern!r} found nothing on page {rule.step + 1}"
            continue
        entry.value = parse_value(kind, entry.matched)
        if entry.value is None and not (kind == "ratio" and entry.matched[:1] in "∞iI"):
            entry.error = f"{entry.matched!r} is not a {kind}"
            continue
        setattr(stats, figure, entry.value)
    # No buffer shown, but a requirement: what can still be downloaded.
    if (
        stats.buffer is None
        and stats.required_ratio
        and stats.uploaded is not None
        and stats.downloaded is not None
    ):
        stats.buffer = max(0, int(stats.uploaded / stats.required_ratio) - stats.downloaded)
    return stats


async def _run(
    http: httpx.AsyncClient,
    account: TrackerAccount,
    recipe: Recipe,
    delay: float,
    report: Report,
    *,
    session_first: bool,
) -> tuple[TrackerStats, bool]:
    """(the figures, whether it logged in anew)."""
    logged_in_anew = False
    pages = await _pages(http, account, recipe, report) if session_first else None
    if pages is None:
        if account.auth == AUTH_COOKIE:
            raise SiteError("the session cookie is no longer logged in: paste a fresh one", "auth")
        http.cookies.clear()
        report.steps.clear()
        await _login(http, account, recipe, delay)
        report.login = "logged in"
        logged_in_anew = True
        pages = await _pages(http, account, recipe, report)
        if pages is None:
            raise SiteError(f"logged in, but page 1 does not show {recipe.logged_in!r}", "auth")
    return _figures(recipe, pages, report), logged_in_anew


def _client(
    account: TrackerAccount,
    transport: httpx.AsyncBaseTransport | None,
    trace: Trace | None,
    identity: SiteIdentity | None,
) -> httpx.AsyncClient:
    cookies = cookie_header(account.secret) if account.auth == AUTH_COOKIE else account.session
    return client(account, transport=transport, cookies=cookies, trace=trace, identity=identity)


async def read(
    account: TrackerAccount,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    login_delay: float = LOGIN_DELAY,
    trace: Trace | None = None,
    identity: SiteIdentity | None = None,
) -> Reading:
    recipe = account.recipe
    if recipe is None:
        raise SiteError("this tracker has no recipe: build one in the workbench", "parse")
    report = Report()
    async with _client(account, transport, trace, identity) as http:
        stats, anew = await _run(
            http,
            account,
            recipe,
            login_delay,
            report,
            session_first=account.auth == AUTH_COOKIE or bool(account.session),
        )
        if all(getattr(stats, f) is None for f in CORE):
            missed = "; ".join(f.error for f in report.fields if f.error)
            raise SiteError(f"the recipe found no upload, download or ratio: {missed}", "parse")
        keep = (
            cookie_dict(http.cookies)
            if account.auth != AUTH_COOKIE and (anew or account.session)
            else None
        )
        return Reading(stats, session=keep)


async def explain(
    account: TrackerAccount,
    recipe: Recipe,
    *,
    transport: httpx.AsyncBaseTransport | None = None,
    login_delay: float = LOGIN_DELAY,
    identity: SiteIdentity | None = None,
) -> Report:
    """Run ``recipe`` afresh — logging in, not reusing a session — and say
    what each step and each figure did. Nothing is recorded."""
    report = Report()
    fresh = account.model_copy(update={"session": {}})
    try:
        async with _client(fresh, transport, None, identity) as http:
            report.stats, _ = await _run(
                http,
                fresh,
                recipe,
                login_delay,
                report,
                session_first=fresh.auth == AUTH_COOKIE,
            )
    except SiteError as err:
        report.error = str(err)
    except httpx.HTTPError as err:
        report.error = f"cannot reach {account.base_url}: {err}"
    return report
