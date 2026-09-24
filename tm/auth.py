"""Authentication: one built-in account, a cookie session, double-submit CSRF.

The password is hashed with argon2id and is never decryptable — unlike the
credentials in :mod:`tm.secret`, it is only ever verified. The encoding is
the same six-part PHC string the Go build wrote, so an existing account
keeps working.
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import ipaddress
import secrets
import time
from dataclasses import dataclass

from argon2 import PasswordHasher, low_level
from argon2.low_level import Type

from tm import metrics
from tm.config import Security
from tm.store import NotFoundError, Store

__all__ = [
    "CSRF_COOKIE",
    "CSRF_HEADER",
    "SESSION_COOKIE",
    "AuthError",
    "BadPasswordError",
    "CSRFError",
    "Manager",
    "NoSessionError",
    "NoUserError",
    "RateLimitedError",
    "Session",
    "WeakPasswordError",
    "client_ip",
    "hash_password",
    "verify_password",
]

SESSION_COOKIE = "tm_session"
CSRF_COOKIE = "tm_csrf"
CSRF_HEADER = "X-CSRF-Token"

#: argon2id parameters. 64 MiB is a deliberate cost: this hash is computed
#: at most once per login, and a leaked database should be expensive to
#: attack offline.
ARGON_TIME = 3
ARGON_MEMORY = 64 * 1024
ARGON_THREADS = 4
ARGON_KEY_LEN = 32
ARGON_SALT_LEN = 16

MIN_PASSWORD_LENGTH = 8
RATE_WINDOW = 15 * 60


class AuthError(Exception):
    """Base for everything the API maps to a status code."""


class NoSessionError(AuthError):
    """Not authenticated."""


class BadPasswordError(AuthError):
    """Invalid username or password."""


class NoUserError(AuthError):
    """No account configured."""


class RateLimitedError(AuthError):
    """Too many failed attempts."""


class CSRFError(AuthError):
    """CSRF token missing or mismatched."""


class WeakPasswordError(AuthError):
    """Password below the minimum length."""


def _b64(raw: bytes) -> str:
    """Base64 without padding, as Go's RawStdEncoding wrote it."""
    return base64.b64encode(raw).decode().rstrip("=")


def _unb64(text: str) -> bytes:
    return base64.b64decode(text + "=" * (-len(text) % 4))


def hash_password(password: str) -> str:
    """Hash a password into the PHC string the Go build produced."""
    if len(password) < MIN_PASSWORD_LENGTH:
        raise WeakPasswordError(f"password must be at least {MIN_PASSWORD_LENGTH} characters")
    salt = secrets.token_bytes(ARGON_SALT_LEN)
    raw = low_level.hash_secret_raw(
        password.encode(),
        salt,
        time_cost=ARGON_TIME,
        memory_cost=ARGON_MEMORY,
        parallelism=ARGON_THREADS,
        hash_len=ARGON_KEY_LEN,
        type=Type.ID,
    )
    return (
        f"$argon2id$v=19$m={ARGON_MEMORY},t={ARGON_TIME},p={ARGON_THREADS}${_b64(salt)}${_b64(raw)}"
    )


def verify_password(encoded: str, password: str) -> bool:
    """Check a password against an encoded hash.

    The parameters come from the hash itself, so old hashes keep verifying
    after the cost is raised — and hashes written by the Go build verify
    unchanged.
    """
    parts = encoded.split("$")
    if len(parts) != 6 or parts[1] != "argon2id":
        return False
    try:
        params = dict(pair.split("=", 1) for pair in parts[3].split(","))
        salt = _unb64(parts[4])
        want = _unb64(parts[5])
        got = low_level.hash_secret_raw(
            password.encode(),
            salt,
            time_cost=int(params["t"]),
            memory_cost=int(params["m"]),
            parallelism=int(params["p"]),
            hash_len=len(want),
            type=Type.ID,
        )
    except Exception:
        return False
    return hmac.compare_digest(got, want)


@dataclass(frozen=True, slots=True)
class Session:
    """The live session, for ``GET /auth/session``."""

    username: str
    expires_at: int


@dataclass
class _Bucket:
    count: int
    reset: float


def new_token() -> str:
    return base64.urlsafe_b64encode(secrets.token_bytes(32)).decode().rstrip("=")


def hash_token(token: str) -> bytes:
    """What reaches the database: a leaked table must not hand out live
    sessions."""
    return hashlib.sha256(token.encode()).digest()


def client_ip(peer: str, forwarded_for: str, trusted_proxies: list[str]) -> str:
    """Resolve the caller's address.

    ``X-Forwarded-For`` is believed only when the immediate peer is a
    trusted proxy: the login throttle keys on this, and an untrusted header
    makes it trivially bypassable.
    """
    host = peer
    if not trusted_proxies:
        return host
    try:
        address = ipaddress.ip_address(host)
    except ValueError:
        return host
    trusted = False
    for entry in trusted_proxies:
        try:
            network = ipaddress.ip_network(entry.strip(), strict=False)
        except ValueError:
            continue
        if address in network:
            trusted = True
            break
    if not trusted or not forwarded_for:
        return host
    first = forwarded_for.split(",")[0].strip()
    return first or host


class Manager:
    """Owns authentication state."""

    def __init__(
        self, store: Store, cfg: Security, trusted_proxies: list[str] | None = None
    ) -> None:
        self.store = store
        self.cfg = cfg
        self.trusted_proxies = trusted_proxies or []
        self._attempts: dict[str, _Bucket] = {}
        self._hasher = PasswordHasher()

    # ── Accounts ─────────────────────────────────────────────────────────

    async def set_password(self, username: str, password: str) -> None:
        """Create or replace the account and end every session.

        Changing the password must log out anyone holding an old one.
        """
        if not username.strip():
            raise AuthError("username must not be empty")
        await self.store.set_user(username, hash_password(password))
        await self.store.delete_all_sessions()

    async def change_password(self, current: str, next_password: str) -> None:
        try:
            user = await self.store.get_user()
        except NotFoundError as err:
            raise NoUserError("no account configured") from err
        if not verify_password(user.password_hash, current):
            metrics.auth_failures.inc()
            raise BadPasswordError("invalid username or password")
        await self.set_password(user.username, next_password)

    # ── Login ────────────────────────────────────────────────────────────

    async def login(
        self, username: str, password: str, ip: str, user_agent: str
    ) -> tuple[str, str, int]:
        """Verify credentials and create a session.

        Returns the session token, the CSRF token and the TTL in seconds;
        the caller sets the cookies, because that is a transport concern.
        """
        if not self._allow(ip):
            raise RateLimitedError("too many failed attempts")

        try:
            user = await self.store.get_user()
        except NotFoundError as err:
            raise NoUserError("no account configured") from err

        # Verify the hash even when the username is wrong, so a wrong
        # username and a wrong password take the same time.
        ok = verify_password(user.password_hash, password)
        if not hmac.compare_digest(user.username, username):
            ok = False
        if not ok:
            self._fail(ip)
            metrics.auth_failures.inc()
            raise BadPasswordError("invalid username or password")
        self._reset(ip)

        token = new_token()
        ttl = int(self.cfg.session_ttl.total_seconds()) or 720 * 3600
        await self.store.create_session(hash_token(token), ttl, user_agent, ip)
        return token, new_token(), ttl

    async def logout(self, session_token: str) -> None:
        if session_token:
            await self.store.delete_session(hash_token(session_token))

    async def authenticate(self, session_token: str) -> Session:
        """Validate the session cookie."""
        if not session_token:
            raise NoSessionError("sign in to continue")
        idle = int(self.cfg.session_idle_ttl.total_seconds())
        try:
            session = await self.store.touch_session(hash_token(session_token), idle)
            user = await self.store.get_user()
        except NotFoundError as err:
            raise NoSessionError("sign in to continue") from err
        return Session(username=user.username, expires_at=session.expires_at)

    def check_csrf(self, method: str, cookie: str, header: str) -> None:
        """Enforce the double-submit token on mutating requests."""
        if method in ("GET", "HEAD", "OPTIONS"):
            return
        if not cookie or not header or not hmac.compare_digest(cookie, header):
            raise CSRFError("csrf token missing or mismatched")

    # ── Rate limiting ────────────────────────────────────────────────────

    def _allow(self, ip: str) -> bool:
        limit = self.cfg.login_rate_limit
        if limit <= 0:
            return True
        bucket = self._attempts.get(ip)
        if bucket is None or time.monotonic() > bucket.reset:
            return True
        return bucket.count < limit

    def _fail(self, ip: str) -> None:
        now = time.monotonic()
        bucket = self._attempts.get(ip)
        if bucket is None or now > bucket.reset:
            self._attempts[ip] = _Bucket(count=1, reset=now + RATE_WINDOW)
        else:
            bucket.count += 1
        # Opportunistic cleanup: this map is only written on failure, so it
        # never grows large enough to need anything cleverer.
        for key in [k for k, v in self._attempts.items() if now > v.reset]:
            del self._attempts[key]

    def _reset(self, ip: str) -> None:
        self._attempts.pop(ip, None)

    # ── Cookie shaping ───────────────────────────────────────────────────

    @property
    def same_site(self) -> str:
        value = self.cfg.cookie_same_site.lower()
        return value if value in ("strict", "none") else "lax"
