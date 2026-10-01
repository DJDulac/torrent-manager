"""Trackers on no known software: the recipe engine, and the workbench a
recipe is built in."""

from __future__ import annotations

from datetime import datetime

import httpx
import pytest

from tests.conftest import PASSWORD
from tests.fake_sites import GIB, PASSKEY, TIB, FakeCustomSite, FakeFlareSolverr
from tm import auth as tm_auth
from tm.action import Dispatcher
from tm.api import Deps, create_app
from tm.config import Config
from tm.models import Recipe, RecipeLogin, RecipeRule, RecipeStep, Tracker
from tm.qbit import Pool
from tm.sites import SiteError
from tm.sites.html import page_text
from tm.sites.labels import candidates
from tm.sites.workbench import mask
from tm.sites.worker import SiteStats
from tm.sse import Hub
from tm.store import InvalidError, Store

SITE = "https://custom.test"


def recipe(**changes) -> Recipe:
    base = Recipe(
        login=RecipeLogin(
            url="/login.php", form=1, username_field="nick", password_field="pass_word"
        ),
        logged_in="logout",
        steps=[
            RecipeStep(url="/index.php", captures={"user_id": r"userdetails\.php\?id=(\d+)"}),
            RecipeStep(url="/userdetails.php?id={user_id}"),
        ],
        fields={
            "uploaded": RecipeRule(step=1, kind="label", pattern="Uploaded"),
            "downloaded": RecipeRule(step=1, kind="label", pattern="Downloaded"),
            "ratio": RecipeRule(step=1, kind="label", pattern="Share ratio"),
            "bonus": RecipeRule(step=1, kind="regex", pattern=r"Seedbonus \| ([\d,.]+)"),
            "hit_and_runs": RecipeRule(step=1, kind="label", pattern="Hit & Runs"),
        },
    )
    return base.model_copy(update=changes)


@pytest.fixture
async def tracker(store: Store) -> int:
    return await store.upsert_tracker(Tracker(slug="odd", name="Odd", site_url=SITE))


async def account(store: Store, tracker: int, the_recipe: Recipe | None = None, **kw) -> None:
    await store.set_tracker_account(
        tracker,
        engine="custom",
        base_url=SITE,
        auth=kw.pop("auth", "password"),
        username="me",
        secret_value=kw.pop("secret", "pw"),
        recipe=the_recipe or recipe(),
        **kw,
    )


def worker(store: Store, site: FakeCustomSite | FakeFlareSolverr) -> SiteStats:
    return SiteStats(store, transport=site.transport(), login_delay=0)


# ── Reading with a recipe ────────────────────────────────────────────────


async def test_a_recipe_logs_in_follows_its_capture_and_reads(store: Store, tracker: int) -> None:
    site = FakeCustomSite()
    await account(store, tracker)
    stats = await worker(store, site).refresh(tracker)
    assert (stats.uploaded, stats.downloaded) == (round(1.21 * TIB), 400 * GIB)
    assert (stats.ratio, stats.bonus, stats.hit_and_runs) == (3.103, 5432.1, 2)
    assert stats.seeding is None, "no rule, no figure"

    await worker(store, site).refresh(tracker)
    assert site.logins == 1, "the session is kept and reused"


async def test_a_page_can_use_the_username(store: Store, tracker: int) -> None:
    by_name = recipe(steps=[RecipeStep(url="/userdetails.php?name={username}")])
    by_name.fields = {k: r.model_copy(update={"step": 0}) for k, r in recipe().fields.items()}
    await account(store, tracker, by_name)
    assert (await worker(store, FakeCustomSite()).refresh(tracker)).ratio == 3.103


async def test_rules_that_miss_leave_their_figure_empty(store: Store, tracker: int) -> None:
    missing = recipe()
    missing.fields["seeding"] = RecipeRule(step=1, kind="label", pattern="Seeding now")
    await account(store, tracker, missing)
    stats = await worker(store, FakeCustomSite()).refresh(tracker)
    assert stats.seeding is None and stats.ratio == 3.103

    nothing = recipe(fields={"ratio": RecipeRule(step=1, kind="label", pattern="Nope")})
    await account(store, tracker, nothing)
    with pytest.raises(
        SiteError, match="found no upload, download or ratio: 'Nope' found nothing"
    ) as caught:
        await worker(store, FakeCustomSite()).refresh(tracker)
    assert caught.value.reason == "parse"


async def test_a_refused_login_quotes_the_site(store: Store, tracker: int) -> None:
    await account(store, tracker, secret="wrong")
    with pytest.raises(SiteError, match="Username or password incorrect"):
        await worker(store, FakeCustomSite()).refresh(tracker)


async def test_a_recipe_with_a_pasted_cookie(store: Store, tracker: int) -> None:
    site = FakeCustomSite()
    site.sessions.add("pasted")
    await account(store, tracker, recipe(login=None), auth="cookie", secret="pass=pasted; uid=7")
    assert (await worker(store, site).refresh(tracker)).ratio == 3.103
    assert site.logins == 0


async def test_a_recipe_through_flaresolverr(store: Store, tracker: int) -> None:
    site = FakeCustomSite()
    site.guard = "cloudflare"
    solver = FakeFlareSolverr(site)
    await store.set_flaresolverr_url(FakeFlareSolverr.URL)
    await account(store, tracker, via_flaresolverr=True)
    stats = await worker(store, solver).refresh(tracker)
    assert stats.ratio == 3.103 and site.refused == 0


async def test_explain_says_what_each_part_did(store: Store, tracker: int) -> None:
    from tm.sites.custom import explain

    await account(store, tracker)
    stored = await store.get_tracker_account(tracker, open_secrets=True)
    trying = recipe()
    trying.fields["seeding"] = RecipeRule(step=1, kind="label", pattern="Seeding now")
    report = await explain(stored, trying, transport=FakeCustomSite().transport(), login_delay=0)
    assert report.login == "logged in" and report.error == ""
    first, second = report.steps
    assert first.captures == {"user_id": "7"} and first.logged_in
    assert second.url == "/userdetails.php?id=7" and second.status == 200
    by_figure = {f.figure: f for f in report.fields}
    assert (by_figure["ratio"].matched, by_figure["ratio"].value) == ("3.103", 3.103)
    assert by_figure["seeding"].error == "'Seeding now' found nothing on page 2"
    assert report.stats is not None and report.stats.ratio == 3.103


# ── What a recipe must be ────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("changes", "message"),
    [
        ({"steps": []}, "at least one page and one figure"),
        ({"login": None}, "needs the login page and its fields"),
        ({"fields": {"ratio": RecipeRule(step=5, pattern="Ratio")}}, "there is no page 6"),
        ({"fields": {"karma": RecipeRule(pattern="Karma")}}, "no figure 'karma'"),
        ({"fields": {"ratio": RecipeRule(kind="regex", pattern="Ratio (")}}, "does not compile"),
        ({"fields": {"ratio": RecipeRule(kind="regex", pattern="Ratio")}}, "needs a group"),
        ({"steps": [RecipeStep(url="/x", captures={"User Id": "(x)"})]}, "is not a name"),
    ],
)
async def test_a_recipe_is_checked_before_it_is_kept(
    store: Store, tracker: int, changes: dict, message: str
) -> None:
    with pytest.raises(InvalidError, match=message):
        await account(store, tracker, recipe(**changes))


async def test_another_engine_keeps_no_recipe(store: Store, tracker: int) -> None:
    await store.set_tracker_account(
        tracker,
        engine="xbtit",
        base_url=SITE,
        auth="password",
        username="me",
        secret_value="pw",
        recipe=recipe(),
    )
    assert (await store.get_tracker_account(tracker)).recipe is None


# ── What the workbench sees ──────────────────────────────────────────────


def test_candidates_and_their_guesses() -> None:
    import asyncio

    html = asyncio.run(_profile())
    found = {c.label: (c.value, c.guess) for c in candidates(page_text(html))}
    assert found["Uploaded"] == ("1.21 TB", "uploaded")
    assert found["Share ratio"] == ("3.103", "ratio")
    assert found["Hit & Runs"] == ("2", "hit_and_runs")
    assert "Joined" not in found, "a date is no figure"


async def _profile() -> str:
    site = FakeCustomSite()
    site.sessions.add("s")
    return site.handle(
        httpx.Request("GET", f"{SITE}/userdetails.php?id=7", headers={"cookie": "pass=s"})
    ).text


def test_long_tokens_are_masked() -> None:
    assert mask(f"key {PASSKEY} and ratio 3.103") == "key 0123… and ratio 3.103"
    assert mask("Supercalifragilisticexpialidocious") == "Supercalifragilisticexpialidocious"


# ── Over HTTP ────────────────────────────────────────────────────────────


@pytest.fixture
async def api(store: Store):
    site = FakeCustomSite()
    cfg = Config()
    cfg.security.cookie_secure = False
    cfg.metrics.enabled = False
    manager = tm_auth.Manager(store, cfg.security)
    await manager.set_password("admin", PASSWORD)
    hub, pool = Hub(start_revision=store.revision), Pool()
    deps = Deps(
        store=store,
        auth=manager,
        hub=hub,
        clients=pool,
        config=cfg,
        version="test",
        started=datetime.now(),
        actions=Dispatcher(store, pool, hub, cfg.actions, cfg.poll),
        sites=SiteStats(store, hub, transport=site.transport(), login_delay=0),
    )
    transport = httpx.ASGITransport(app=create_app(deps))
    async with httpx.AsyncClient(transport=transport, base_url="http://tm.test") as c:
        await c.post("/api/v1/auth/login", json={"username": "admin", "password": PASSWORD})
        c.headers["X-CSRF-Token"] = c.cookies[tm_auth.CSRF_COOKIE]
        c.site = site  # type: ignore[attr-defined]
        yield c


FORM = {"base_url": SITE, "auth": "password", "username": "me", "secret": "pw"}
LOGIN = {"url": "/login.php", "form": 1, "username_field": "nick", "password_field": "pass_word"}


async def test_the_workbench_over_http(api: httpx.AsyncClient, tracker: int) -> None:
    # The login page, as a stranger: its two forms, the second the login.
    login_page = (
        await api.post(
            "/api/v1/trackers/odd/workbench/page",
            json={**FORM, "url": "/login.php", "session": False},
        )
    ).json()
    assert login_page["title"] == "Login" and not login_page["logged_in"]
    assert [f["passwords"] for f in login_page["forms"]] == [[], ["pass_word"]]
    assert login_page["forms"][1]["texts"] == ["nick"]

    # Profile before logging in: sent to the login page.
    before = (
        await api.post(
            "/api/v1/trackers/odd/workbench/page", json={**FORM, "url": "/userdetails.php?id=7"}
        )
    ).json()
    assert before["final_url"].endswith("/login.php")

    refused = (
        await api.post(
            "/api/v1/trackers/odd/workbench/login", json={**FORM, "secret": "nope", "login": LOGIN}
        )
    ).json()
    assert refused["logged_in"] is False and "Username or password incorrect" in refused["error"]
    tried = (
        await api.post("/api/v1/trackers/odd/workbench/login", json={**FORM, "login": LOGIN})
    ).json()
    assert tried == {"logged_in": True, "cookies": ["pass"]}

    # Now logged in with the workbench's session: the pairs, the passkey masked.
    profile = (
        await api.post(
            "/api/v1/trackers/odd/workbench/page", json={**FORM, "url": "/userdetails.php?id=7"}
        )
    ).json()
    assert profile["logged_in"]
    assert {"label": "Share ratio", "value": "3.103", "kind": "ratio", "guess": "ratio"} in profile[
        "candidates"
    ]
    assert PASSKEY not in str(profile) and "0123…" in profile["text"]

    report = (
        await api.post(
            "/api/v1/trackers/odd/workbench/explain", json={**FORM, "recipe": recipe().model_dump()}
        )
    ).json()
    assert report["error"] == "" and report["stats"]["ratio"] == 3.103
    assert report["steps"][0]["captures"] == {"user_id": "7"}

    # Saved: the recipe is served back, the secret never.
    saved = await api.put(
        "/api/v1/trackers/odd/account",
        json={
            "engine": "custom",
            "base_url": SITE,
            "auth": "password",
            "username": "me",
            "secret": "pw",
            "recipe": recipe().model_dump(),
        },
    )
    assert saved.status_code == 200, saved.text
    assert saved.json()["recipe"]["steps"][1]["url"] == "/userdetails.php?id={user_id}"
    assert '"pw"' not in saved.text
    read = await api.post("/api/v1/trackers/odd/account/refresh")
    assert read.json()["ratio"] == 3.103

    # With the stored password, the workbench needs no secret sent.
    again = (
        await api.post(
            "/api/v1/trackers/odd/workbench/login", json={**FORM, "secret": "", "login": LOGIN}
        )
    ).json()
    assert again["logged_in"] is True


async def test_the_workbench_needs_a_secret(api: httpx.AsyncClient, tracker: int) -> None:
    response = await api.post(
        "/api/v1/trackers/odd/workbench/login", json={**FORM, "secret": "", "login": LOGIN}
    )
    assert response.status_code == 422 and "password is needed" in response.text
