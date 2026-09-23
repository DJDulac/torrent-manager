"""The single built-in account, and its sessions.

Only session token *hashes* are stored. A database leak must not hand out
live sessions, and there is never a reason to read a token back.
"""

from __future__ import annotations

from dataclasses import dataclass

from tm.store.base import NotFoundError, StoreBase, now

__all__ = ["AuthQueries", "Session", "User"]

#: How stale a session's last_used may get before it is written again.
#: Every authenticated request would otherwise contend for the single
#: SQLite writer just to record that someone is still reading.
TOUCH_INTERVAL = 60


@dataclass(frozen=True, slots=True)
class User:
    username: str
    password_hash: str
    updated_at: int


@dataclass(frozen=True, slots=True)
class Session:
    created_at: int
    last_used: int
    expires_at: int


class AuthQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    async def get_user(self) -> User:
        row = await self.fetch_one(
            "SELECT username, password_hash, updated_at FROM app_user WHERE id = 1"
        )
        if row is None:
            raise NotFoundError("no account configured")
        return User(username=row[0], password_hash=row[1], updated_at=row[2])

    async def set_user(self, username: str, password_hash: str) -> None:
        """Create or replace the account."""
        await self.execute(
            """INSERT INTO app_user (id, username, password_hash, updated_at) VALUES (1,?,?,?)
               ON CONFLICT(id) DO UPDATE SET username=excluded.username,
                   password_hash=excluded.password_hash, updated_at=excluded.updated_at""",
            (username, password_hash, now()),
        )

    async def has_user(self) -> bool:
        """Whether an account exists.

        The UI shows a setup prompt rather than a login form nothing can
        satisfy.
        """
        return int(await self.fetch_value("SELECT COUNT(*) FROM app_user", default=0)) > 0

    async def create_session(
        self, token_hash: bytes, ttl_seconds: int, user_agent: str, ip: str
    ) -> None:
        timestamp = now()
        await self.execute(
            """INSERT INTO sessions
                   (token_hash, created_at, last_used, expires_at, user_agent, ip)
               VALUES (?,?,?,?,?,?)""",
            (token_hash, timestamp, timestamp, timestamp + ttl_seconds, user_agent, ip),
        )

    async def touch_session(self, token_hash: bytes, idle_ttl_seconds: int) -> Session:
        """Validate a token and refresh its idle timer.

        An expired or idle-expired session is deleted and reported as not
        found, so a stale cookie cannot be resurrected by a later request.
        """
        row = await self.fetch_one(
            "SELECT created_at, last_used, expires_at FROM sessions WHERE token_hash = ?",
            (token_hash,),
        )
        if row is None:
            raise NotFoundError("no such session")
        session = Session(created_at=row[0], last_used=row[1], expires_at=row[2])

        timestamp = now()
        idle_cutoff = timestamp - idle_ttl_seconds if idle_ttl_seconds > 0 else 0
        if session.expires_at < timestamp or session.last_used < idle_cutoff:
            await self.delete_session(token_hash)
            raise NotFoundError("session expired")

        if timestamp - session.last_used > TOUCH_INTERVAL:
            await self.execute(
                "UPDATE sessions SET last_used = ? WHERE token_hash = ?", (timestamp, token_hash)
            )
        return session

    async def delete_session(self, token_hash: bytes) -> None:
        await self.execute("DELETE FROM sessions WHERE token_hash = ?", (token_hash,))

    async def delete_all_sessions(self) -> int:
        """End every session, as a password change does."""
        return await self.execute("DELETE FROM sessions")

    async def count_sessions(self) -> int:
        return int(
            await self.fetch_value(
                "SELECT COUNT(*) FROM sessions WHERE expires_at > ?", (now(),), default=0
            )
        )

    async def prune_sessions(self) -> int:
        """Drop expired sessions. The maintenance pass calls this."""
        return await self.execute("DELETE FROM sessions WHERE expires_at < ?", (now(),))
