"""Your accounts on trackers' sites, and the stats read from them.

The secret — an API key, a password, or a pasted session cookie — and the
cookies a login returned are sealed like an instance password: bound to the
tracker, never served. See docs/trackers.md.
"""

from __future__ import annotations

import json
from typing import Any
from urllib.parse import urlsplit

from tm import secret
from tm.models import ENGINE_AUTHS, SiteIdentity, TrackerAccount, TrackerStats
from tm.store.base import InvalidError, NotFoundError, StoreBase, now

__all__ = ["AccountQueries", "normalise_site_url"]

_COLUMNS = """engine, base_url, auth, username, secret_enc, session_enc, enabled,
              last_attempt_at, last_success_at, last_error, via_flaresolverr"""
_STATS = """at, uploaded, downloaded, ratio, required_ratio, buffer, bonus, seeding,
            leeching, hit_and_runs, user_class"""


def normalise_site_url(url: str) -> str:
    """The site's root: scheme and host, and a path prefix if it has one."""
    value = url.strip().rstrip("/")
    parts = urlsplit(value)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise InvalidError(f"{url!r} is not a site address (https://tracker.example)")
    if parts.query or parts.fragment:
        raise InvalidError("the site address takes no query or fragment")
    return value


def _stats(row: Any) -> TrackerStats:
    return TrackerStats(
        at=row[0],
        uploaded=row[1],
        downloaded=row[2],
        ratio=row[3],
        required_ratio=row[4],
        buffer=row[5],
        bonus=row[6],
        seeding=row[7],
        leeching=row[8],
        hit_and_runs=row[9],
        user_class=row[10] or "",
    )


class AccountQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    def _account(self, tracker_id: int, row: Any, *, open_secrets: bool) -> TrackerAccount:
        account = TrackerAccount(
            engine=row[0],
            base_url=row[1],
            auth=row[2],
            username=row[3],
            has_secret=row[4] is not None,
            enabled=bool(row[6]),
            last_attempt_at=row[7] or 0,
            last_success_at=row[8] or 0,
            last_error=row[9] or "",
            via_flaresolverr=bool(row[10]),
        )
        if open_secrets and self.box is not None:
            try:
                if row[4] is not None:
                    account.secret = self.box.open(row[4], secret.ad("tracker-account", tracker_id))
                if row[5] is not None:
                    account.session = json.loads(
                        self.box.open(row[5], secret.ad("tracker-session", tracker_id))
                    )
            except secret.UndecryptableError:
                account.undecryptable = True
                account.secret, account.session = "", {}
        return account

    async def get_tracker_account(
        self, tracker_id: int, *, open_secrets: bool = False
    ) -> TrackerAccount:
        row = await self.fetch_one(
            f"SELECT {_COLUMNS} FROM tracker_accounts WHERE tracker_id = ?", (tracker_id,)
        )
        if row is None:
            raise NotFoundError("no account is set for this tracker")
        return self._account(tracker_id, row, open_secrets=open_secrets)

    async def set_tracker_account(
        self,
        tracker_id: int,
        *,
        engine: str,
        base_url: str,
        auth: str,
        username: str = "",
        secret_value: str | None = None,
        enabled: bool = True,
        via_flaresolverr: bool = False,
    ) -> TrackerAccount:
        """Create or change the account. ``secret_value`` None keeps the
        stored one — possible only while the way of logging in is the same.
        Any change to where or how tm logs in drops the saved session."""
        if engine not in ENGINE_AUTHS:
            raise InvalidError(
                f"unknown engine {engine!r}; expected one of {', '.join(ENGINE_AUTHS)}"
            )
        if auth not in ENGINE_AUTHS[engine]:
            raise InvalidError(
                f"{engine} logs in with {' or '.join(ENGINE_AUTHS[engine])}, not {auth!r}"
            )
        base_url = normalise_site_url(base_url)
        username = username.strip()
        if auth == "password" and not username:
            raise InvalidError("a password login needs the username")
        if self.box is None:
            raise InvalidError("no encryption key: credentials cannot be stored")

        async with self.transaction() as conn:
            async with conn.execute(
                """SELECT engine, base_url, auth, username, via_flaresolverr
                   FROM tracker_accounts WHERE tracker_id = ?""",
                (tracker_id,),
            ) as cursor:
                before = await cursor.fetchone()
            # A session belongs to where and how it was made: FlareSolverr's
            # browser holds cookies of its own.
            same_login = before is not None and tuple(before) == (
                engine,
                base_url,
                auth,
                username,
                int(via_flaresolverr),
            )
            if secret_value is None or not secret_value.strip():
                if before is None or before[2] != auth:
                    raise InvalidError(f"the {auth.replace('_', ' ')} is needed")
                sealed_secret = None
            else:
                sealed_secret = self.box.seal(
                    secret_value.strip(), secret.ad("tracker-account", tracker_id)
                )
            if before is None:
                await conn.execute(
                    """INSERT INTO tracker_accounts
                         (tracker_id, engine, base_url, auth, username, secret_enc, enabled,
                          via_flaresolverr)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?)""",
                    (
                        tracker_id,
                        engine,
                        base_url,
                        auth,
                        username,
                        sealed_secret,
                        enabled,
                        via_flaresolverr,
                    ),
                )
            else:
                await conn.execute(
                    """UPDATE tracker_accounts SET engine = ?, base_url = ?, auth = ?,
                         username = ?, enabled = ?, via_flaresolverr = ?,
                         secret_enc = COALESCE(?, secret_enc),
                         session_enc = CASE WHEN ? THEN session_enc ELSE NULL END,
                         last_error = CASE WHEN ? THEN last_error ELSE '' END
                       WHERE tracker_id = ?""",
                    (
                        engine,
                        base_url,
                        auth,
                        username,
                        enabled,
                        via_flaresolverr,
                        sealed_secret,
                        same_login and sealed_secret is None,
                        same_login and sealed_secret is None,
                        tracker_id,
                    ),
                )
        self.bump_revision()
        return await self.get_tracker_account(tracker_id)

    async def delete_tracker_account(self, tracker_id: int) -> None:
        """Forget the account and its session. Readings already taken stay."""
        if (
            await self.execute("DELETE FROM tracker_accounts WHERE tracker_id = ?", (tracker_id,))
            == 0
        ):
            raise NotFoundError("no account is set for this tracker")
        self.bump_revision()

    async def save_site_session(self, tracker_id: int, cookies: dict[str, str]) -> None:
        """Keep the cookies a login returned, so the next reading need not
        log in again. An empty dict forgets them."""
        sealed = (
            self.box.seal(json.dumps(cookies), secret.ad("tracker-session", tracker_id))
            if cookies and self.box is not None
            else None
        )
        await self.execute(
            "UPDATE tracker_accounts SET session_enc = ? WHERE tracker_id = ?",
            (sealed, tracker_id),
        )

    async def accounts_due(self, older_than: int) -> list[int]:
        """Enabled accounts not tried since ``older_than``, longest waiting first."""
        rows = await self.fetch_all(
            """SELECT tracker_id FROM tracker_accounts
               WHERE enabled = 1 AND COALESCE(last_attempt_at, 0) < ?
               ORDER BY COALESCE(last_attempt_at, 0), tracker_id""",
            (older_than,),
        )
        return [int(r[0]) for r in rows]

    async def record_site_stats(self, tracker_id: int, stats: TrackerStats) -> TrackerStats:
        stats.at = stats.at or now()
        async with self.transaction() as conn:
            await conn.execute(
                f"""INSERT OR REPLACE INTO tracker_stats (tracker_id, {_STATS})
                    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                (
                    tracker_id,
                    stats.at,
                    stats.uploaded,
                    stats.downloaded,
                    stats.ratio,
                    stats.required_ratio,
                    stats.buffer,
                    stats.bonus,
                    stats.seeding,
                    stats.leeching,
                    stats.hit_and_runs,
                    stats.user_class,
                ),
            )
            await conn.execute(
                """UPDATE tracker_accounts SET last_attempt_at = ?, last_success_at = ?,
                     last_error = '' WHERE tracker_id = ?""",
                (stats.at, stats.at, tracker_id),
            )
        self.bump_revision()
        return stats

    async def record_site_failure(self, tracker_id: int, error: str) -> None:
        await self.execute(
            "UPDATE tracker_accounts SET last_attempt_at = ?, last_error = ? WHERE tracker_id = ?",
            (now(), error, tracker_id),
        )
        self.bump_revision()

    async def site_stats_history(self, tracker_id: int, limit: int = 365) -> list[TrackerStats]:
        """Readings, newest first."""
        rows = await self.fetch_all(
            f"""SELECT {_STATS} FROM tracker_stats WHERE tracker_id = ?
                ORDER BY at DESC LIMIT ?""",
            (tracker_id, limit),
        )
        return [_stats(r) for r in rows]

    async def site_stats_since(self, since: int) -> list[tuple[str, str, list[TrackerStats]]]:
        """Every tracker's readings since ``since``, oldest first:
        (slug, name, readings), by name — for charts across trackers."""
        rows = await self.fetch_all(
            f"""SELECT k.slug, k.name, {", ".join(f"s.{c.strip()}" for c in _STATS.split(","))}
                FROM tracker_stats s JOIN trackers k ON k.id = s.tracker_id
                WHERE s.at >= ?
                ORDER BY k.name COLLATE NOCASE, k.slug, s.at""",
            (since,),
        )
        out: list[tuple[str, str, list[TrackerStats]]] = []
        for row in rows:
            if not out or out[-1][0] != row[0]:
                out.append((row[0], row[1], []))
            out[-1][2].append(_stats(row[2:]))
        return out

    async def latest_site_stats(self) -> dict[int, TrackerStats]:
        """The newest reading of every tracker that has one."""
        rows = await self.fetch_all(
            f"""SELECT tracker_id, {_STATS} FROM tracker_stats s
                WHERE at = (SELECT MAX(at) FROM tracker_stats WHERE tracker_id = s.tracker_id)"""
        )
        return {int(r[0]): _stats(r[1:]) for r in rows}

    async def site_identity(self) -> SiteIdentity:
        row = await self.fetch_one(
            "SELECT user_agent, accept_language FROM site_identity WHERE id = 1"
        )
        return SiteIdentity(user_agent=row[0], accept_language=row[1]) if row else SiteIdentity()

    async def set_site_identity(self, identity: SiteIdentity) -> SiteIdentity:
        """Replace it. A header value cannot hold a line break: one would
        let a stored setting write headers of its own."""
        clean = SiteIdentity(
            user_agent=identity.user_agent.strip(),
            accept_language=identity.accept_language.strip(),
        )
        for label, value in (
            ("User-Agent", clean.user_agent),
            ("Accept-Language", clean.accept_language),
        ):
            if any(c in value for c in "\r\n\0") or len(value) > 512:
                raise InvalidError(f"the {label} must be one line, at most 512 characters")
        await self.execute(
            """INSERT INTO site_identity (id, user_agent, accept_language) VALUES (1, ?, ?)
               ON CONFLICT(id) DO UPDATE SET user_agent = excluded.user_agent,
                   accept_language = excluded.accept_language""",
            (clean.user_agent, clean.accept_language),
        )
        return clean

    async def flaresolverr_url(self) -> str:
        """Where FlareSolverr answers; '' when it is not set."""
        return str(
            await self.fetch_value(
                "SELECT flaresolverr_url FROM site_identity WHERE id = 1", default=""
            )
        )

    async def set_flaresolverr_url(self, url: str) -> str:
        """Set it, or '' to unset. Its root: http://flaresolverr:8191."""
        value = normalise_site_url(url) if url.strip() else ""
        await self.execute(
            """INSERT INTO site_identity (id, flaresolverr_url) VALUES (1, ?)
               ON CONFLICT(id) DO UPDATE SET flaresolverr_url = excluded.flaresolverr_url""",
            (value,),
        )
        return value

    async def tracker_accounts(self) -> dict[int, TrackerAccount]:
        """Every account, secrets left sealed: for the tracker list."""
        rows = await self.fetch_all(f"SELECT tracker_id, {_COLUMNS} FROM tracker_accounts")
        return {int(r[0]): self._account(int(r[0]), r[1:], open_secrets=False) for r in rows}
