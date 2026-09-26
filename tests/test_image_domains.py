"""The sites a presentation may load images from."""

from __future__ import annotations

import json
import sqlite3

import httpx
import pytest
from typer.testing import CliRunner

from tm.cli import EXIT_CONFIG, _register_subcommands, app
from tm.store import InvalidError, NotFoundError, Store

_register_subcommands()


async def decided(store: Store) -> dict[str, str]:
    return {d.domain: d.state for d in await store.image_domains()}


async def test_a_host_stands_for_its_site(store: Store) -> None:
    """Deciding about images2.imgbox.com decides imgbox.com, which covers
    thumbs2.imgbox.com too: the numbered hosts of one site are one choice."""
    saved = await store.set_image_domain("images2.imgbox.com", "allowed")
    assert saved.domain == "imgbox.com"
    await store.set_image_domain("nsm09.casimages.com", "blocked")
    assert await decided(store) == {"imgbox.com": "allowed", "casimages.com": "blocked"}


async def test_an_exact_host_is_kept_as_it_is(store: Store) -> None:
    saved = await store.set_image_domain("images2.imgbox.com", "blocked", exact=True)
    assert saved.domain == "images2.imgbox.com"


async def test_a_url_is_read_for_its_host(store: Store) -> None:
    saved = await store.set_image_domain("https://I.IMGUR.com/abc.png?x=1", "allowed")
    assert saved.domain == "imgur.com"


async def test_a_new_decision_replaces_the_old(store: Store) -> None:
    await store.set_image_domain("imgbox.com", "allowed")
    await store.set_image_domain("imgbox.com", "blocked")
    assert await decided(store) == {"imgbox.com": "blocked"}


@pytest.mark.parametrize("bad", ["", "not a host", "javascript:alert(1)", "a..b", "-x.com"])
async def test_what_is_not_a_host_is_refused(store: Store, bad: str) -> None:
    with pytest.raises(InvalidError):
        await store.set_image_domain(bad, "allowed")
    assert await decided(store) == {}


async def test_an_unknown_state_is_refused(store: Store) -> None:
    with pytest.raises(InvalidError, match="unknown state"):
        await store.set_image_domain("imgbox.com", "maybe")
    with pytest.raises(sqlite3.IntegrityError):
        await store.execute("INSERT INTO image_domains VALUES ('x.com', 'maybe', 0)")


async def test_forgetting(store: Store) -> None:
    await store.set_image_domain("imgbox.com", "blocked")
    await store.forget_image_domain("imgbox.com")
    assert await decided(store) == {}
    with pytest.raises(NotFoundError):
        await store.forget_image_domain("imgbox.com")


# ── Over HTTP ────────────────────────────────────────────────────────────


async def test_over_http(client: httpx.AsyncClient) -> None:
    saved = await client.put(
        "/api/v1/image-domains", json={"host": "thumbs2.imgbox.com", "state": "allowed"}
    )
    assert saved.status_code == 200, saved.text
    assert saved.json()["domain"] == "imgbox.com"
    exact = await client.put(
        "/api/v1/image-domains",
        json={"host": "images2.imgbox.com", "state": "blocked", "exact": True},
    )
    assert exact.json()["domain"] == "images2.imgbox.com"

    listed = (await client.get("/api/v1/image-domains")).json()["items"]
    assert [(d["domain"], d["state"]) for d in listed] == [
        ("images2.imgbox.com", "blocked"),
        ("imgbox.com", "allowed"),
    ]
    assert (await client.delete("/api/v1/image-domains/images2.imgbox.com")).status_code == 200
    assert (await client.delete("/api/v1/image-domains/images2.imgbox.com")).status_code == 404

    bad = await client.put("/api/v1/image-domains", json={"host": "x y", "state": "allowed"})
    assert bad.status_code == 422


# ── The commands ─────────────────────────────────────────────────────────


def test_the_commands(tmp_path) -> None:
    runner = CliRunner()
    config = tmp_path / "config.yaml"
    config.write_text(f"database:\n  path: {tmp_path / 'tm.db'}\nlog:\n  level: error\n")

    def tm(*args: str):
        return runner.invoke(app, ["--config", str(config), *args])

    assert tm("migrate").exit_code == 0
    assert tm("library", "images", "allow", "images2.imgbox.com").stdout == "imgbox.com: allowed\n"
    assert tm("library", "images", "block", "ads.imgbox.com", "--exact").exit_code == 0
    listed = json.loads(tm("-o", "json", "library", "images", "list").stdout)
    assert [(d["domain"], d["state"]) for d in listed] == [
        ("ads.imgbox.com", "blocked"),
        ("imgbox.com", "allowed"),
    ]
    assert tm("library", "images", "forget", "imgbox.com").exit_code == 0
    assert tm("library", "images", "forget", "imgbox.com").exit_code == EXIT_CONFIG
