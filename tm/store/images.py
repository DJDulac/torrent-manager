"""The sites a title's presentation may load images from.

A description embeds images hosted elsewhere, and showing one tells that
site who is looking. Each site is decided once — allowed or blocked — and
until then its images are not loaded. See docs/library.md.
"""

from __future__ import annotations

import re
from urllib.parse import urlsplit

from tm.models import IMAGE_STATES, ImageDomain
from tm.store.base import InvalidError, NotFoundError, StoreBase, now
from tm.store.hosts import normalise_host, registrable_domain

__all__ = ["ImageDomainQueries"]

_HOST = re.compile(r"^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$")


def _host(text: str) -> str:
    """A bare host from what was typed or clicked: a host, or a URL."""
    value = text.strip().lower()
    if value.startswith(("http://", "https://")):
        value = urlsplit(value).hostname or ""
    value = normalise_host(value) if ":" not in value else ""
    if not _HOST.match(value):
        raise InvalidError(f"{text!r} is not a host name")
    return value


class ImageDomainQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    async def image_domains(self) -> list[ImageDomain]:
        rows = await self.fetch_all(
            "SELECT domain, state, decided_at FROM image_domains ORDER BY domain"
        )
        return [ImageDomain(domain=r[0], state=r[1], decided_at=r[2]) for r in rows]

    async def set_image_domain(self, host: str, state: str, *, exact: bool = False) -> ImageDomain:
        """Decide a site. ``host`` becomes its registrable domain — a
        decision about images2.imgbox.com is one about imgbox.com — unless
        ``exact``, which records the host itself."""
        if state not in IMAGE_STATES:
            raise InvalidError(
                f"unknown state {state!r}; expected one of {', '.join(IMAGE_STATES)}"
            )
        value = _host(host)
        domain = value if exact else (registrable_domain(value) or value)
        stamp = now()
        await self.execute(
            """INSERT INTO image_domains (domain, state, decided_at) VALUES (?, ?, ?)
               ON CONFLICT(domain) DO UPDATE SET state = excluded.state,
                   decided_at = excluded.decided_at""",
            (domain, state, stamp),
        )
        return ImageDomain(domain=domain, state=state, decided_at=stamp)

    async def forget_image_domain(self, domain: str) -> None:
        """Undecide a site: its images are held back and asked about again."""
        if await self.execute("DELETE FROM image_domains WHERE domain = ?", (_host(domain),)) == 0:
            raise NotFoundError(f"no decision about {domain!r}")
