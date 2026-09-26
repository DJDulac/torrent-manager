"""A Gazelle and a UNIT3D site, as httpx transports.

Shaped after what each engine serves: Gazelle's ajax.php JSON and
login.php; UNIT3D's Laravel login form (CSRF token, honeypot fields) and
the ratio bar in its top navigation. Each counts its logins, so a test can
tell a reused session from a fresh login.
"""

from __future__ import annotations

import json
import time
from urllib.parse import parse_qs

import httpx

TIB = 1024**4
GIB = 1024**3


def make_torrent(name: str, *, passkey: str = "PASSKEY123", size: int = 1000) -> bytes:
    """A small single-file .torrent announcing with a passkey, as a private
    tracker's download is."""
    from tm.torrentfile.bencode import encode

    return encode(
        {
            b"announce": f"https://unit3d.test/announce/{passkey}".encode(),
            b"info": {
                b"name": name.encode(),
                b"length": size,
                b"piece length": 16384,
                b"pieces": b"\x01" * 20,
                b"private": 1,
            },
        }
    )


#: What the fake UNIT3D serves at /torrents/download/<id>.
DOWNLOADS = {123: make_torrent("Some.Movie.2024.1080p"), 124: make_torrent("Another.Show.S01")}
#: A torrent the site answers with a page instead: rules to accept first.
RULES_FIRST = 666


class FakeGazelle:
    def __init__(self, *, api_key: str = "key-123", password: str = "pw") -> None:
        self.api_key = api_key
        self.password = password
        self.two_factor = False
        self.logins = 0
        self.sessions: set[str] = set()
        self.paranoid = False

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def _authed(self, request: httpx.Request) -> bool:
        if request.headers.get("authorization") == self.api_key:
            return True
        cookies = dict(
            part.strip().split("=", 1)
            for part in request.headers.get("cookie", "").split(";")
            if "=" in part
        )
        return cookies.get("session") in self.sessions

    def handle(self, request: httpx.Request) -> httpx.Response:
        path, params = request.url.path, dict(request.url.params)
        if path == "/login.php" and request.method == "POST":
            form = {k: v[0] for k, v in parse_qs(request.content.decode()).items()}
            if self.two_factor:
                return httpx.Response(200, text="<form>Enter your two-factor code</form>")
            if form.get("username") == "me" and form.get("password") == self.password:
                self.logins += 1
                token = f"s{self.logins}"
                self.sessions.add(token)
                return httpx.Response(
                    302, headers={"location": "index.php", "set-cookie": f"session={token}; Path=/"}
                )
            return httpx.Response(
                200, text="<form action='login.php'>Your username or password was incorrect</form>"
            )
        if path == "/ajax.php":
            if not self._authed(request):
                if request.headers.get("authorization"):
                    return httpx.Response(
                        200, json={"status": "failure", "error": "bad credentials"}
                    )
                return httpx.Response(302, headers={"location": "login.php"})
            if params.get("action") == "index":
                return httpx.Response(
                    200,
                    json={
                        "status": "success",
                        "response": {
                            "username": "me",
                            "id": 42,
                            "userstats": {
                                "uploaded": 2 * TIB,
                                "downloaded": TIB,
                                "ratio": 2.0,
                                "requiredratio": 0.6,
                                "class": "Power User",
                                "bonusPoints": 1234,
                            },
                        },
                    },
                )
            if params.get("action") == "user" and params.get("id") == "42":
                if self.paranoid:
                    return httpx.Response(200, json={"status": "failure", "error": "paranoia"})
                return httpx.Response(
                    200,
                    json={
                        "status": "success",
                        "response": {"community": {"seeding": 120, "leeching": 2}},
                    },
                )
        return httpx.Response(404, text="not found")


RATIO_BAR = """
<nav class="top-nav"><ul class="top-nav__ratio-bar">
  <li class="ratio-bar__uploaded" title="Upload"><a href="https://unit3d.test/users/me/torrents"><i class="fas fa-arrow-up"></i> 1.5 TiB</a></li>
  <li class="ratio-bar__downloaded" title="Download"><a href="https://unit3d.test/users/me/downloads"><i class="fas fa-arrow-down"></i> 512 GiB</a></li>
  <li class="ratio-bar__seeding" title="Seeding"><a href="https://unit3d.test/users/me/active"><i class="fas fa-upload"></i> 321</a></li>
  <li class="ratio-bar__leeching" title="Leeching"><a href="https://unit3d.test/users/me/active"><i class="fas fa-download"></i> 1</a></li>
  <li class="ratio-bar__buffer" title="Buffer"><i class="fas fa-exchange"></i> 1.1 TiB</li>
  <li class="ratio-bar__points" title="My Bonus Points"><a href="https://unit3d.test/users/me/earnings"><i class="fas fa-coins"></i> 12,345.67</a></li>
  <li class="ratio-bar__ratio" title="Ratio"><i class="fas fa-sync-alt"></i> 3.00</li>
</ul>
<a class="top-nav__username" href="https://unit3d.test/users/me">me</a></nav>
"""

# A theme that renamed the item classes: only the titles are left.
TITLED_BAR = """
<ul class="top-nav__ratio-bar">
  <li title="Upload"><span>2 TiB</span></li>
  <li title="Download"><span>0 B</span></li>
  <li title="Ratio"><span>&infin;</span></li>
</ul>
"""


class FakeUnit3d:
    """Like a real UNIT3D login: the form's session cookie must come back
    (or it is a 419), the honeypot refuses a form sent back sooner than
    ``min_seconds`` after it was served — silently, by showing the login
    page again — and a refusal is flashed on the next login page."""

    def __init__(self, *, password: str = "pw", min_seconds: float = 0.2) -> None:
        self.password = password
        self.min_seconds = min_seconds
        self.captcha = False
        self.two_step = False
        self.throttled = False
        self.theme = RATIO_BAR
        self.logins = 0
        self.sessions: set[str] = set()
        self.posted: dict[str, str] = {}
        # Guest session → when its login form was served, and to which
        # User-Agent: the invisible captcha's token is bound to it.
        self.served: dict[str, float] = {}
        self.served_to: dict[str, str] = {}
        self.flash = ""
        # Every request's User-Agent and Accept-Language.
        self.seen: list[tuple[str, str]] = []
        self.downloads: list[int] = []

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def _session(self, request: httpx.Request) -> str:
        cookies = dict(
            part.strip().split("=", 1)
            for part in request.headers.get("cookie", "").split(";")
            if "=" in part
        )
        return cookies.get("laravel_session", "")

    def handle(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path
        self.seen.append(
            (request.headers.get("user-agent", ""), request.headers.get("accept-language", ""))
        )
        if path == "/login" and request.method == "GET":
            captcha = '<div class="cf-turnstile" data-sitekey="x"></div>' if self.captcha else ""
            guest = f"guest{len(self.served)}"
            self.served[guest] = time.monotonic()
            self.served_to[guest] = request.headers.get("user-agent", "")
            flash, self.flash = self.flash, ""
            alert = f'<div class="alert alert-danger">{flash}</div>' if flash else ""
            return httpx.Response(
                200,
                headers={"set-cookie": f"laravel_session={guest}; Path=/"},
                text=f"""<html><body>{alert}<form method="POST" action="https://unit3d.test/login">
                  <input type="hidden" name="_token" value="csrf-abc">
                  <input type="text" name="username"><input type="password" name="password">
                  <input type="hidden" name="_captcha" value="captcha-token">
                  <div style="display:none"><input type="text" name="rnd_empty_q9" value=""></div>
                  <input type="hidden" name="rnd_time_k2" value="1700000000">
                  <div id="my_name_x7_wrap" style="display:none">
                    <input name="my_name_x7" type="text" value="" autocomplete="nope" tabindex="-1">
                    <input name="valid_from" type="text" value="enc-123" autocomplete="nope" tabindex="-1">
                  </div>
                  <input type="checkbox" name="remember" id="remember">
                  {captcha}<button>Login</button></form></body></html>""",
            )
        if path == "/login" and request.method == "POST":
            form = {
                k: v[0]
                for k, v in parse_qs(request.content.decode(), keep_blank_values=True).items()
            }
            self.posted = form
            back = httpx.Response(302, headers={"location": "https://unit3d.test/login"})
            served = self.served.get(self._session(request))
            if served is None or form.get("_token") != "csrf-abc":
                return httpx.Response(419, text="<h1>Page Expired</h1>")
            if (
                form.get("valid_from") != "enc-123"
                or form.get("my_name_x7") != ""
                or time.monotonic() - served < self.min_seconds
            ):
                return back  # the honeypot: no word of why
            guest = self._session(request)
            if (
                form.get("_captcha") != "captcha-token"
                or form.get("rnd_empty_q9") != ""
                or form.get("rnd_time_k2") != "1700000000"
                or request.headers.get("user-agent", "") != self.served_to.get(guest)
            ):
                # The invisible captcha: its hidden-by-style field must come
                # back empty, from the browser the form was served to.
                self.flash = "Captcha error"
                return back
            if self.throttled:
                self.flash = "Too many login attempts. Please try again in 60 seconds."
                return back
            if form.get("username") != "me" or form.get("password") != self.password:
                self.flash = "These credentials do not match our records."
                return back
            self.logins += 1
            token = f"auth{self.logins}"
            self.sessions.add(token)
            target = "https://unit3d.test/two-step" if self.two_step else "https://unit3d.test/"
            return httpx.Response(
                302, headers={"location": target, "set-cookie": f"laravel_session={token}; Path=/"}
            )
        if path == "/two-step":
            return httpx.Response(200, text="<form>Enter the code</form>")
        if self._session(request) not in self.sessions:
            return httpx.Response(302, headers={"location": "https://unit3d.test/login"})
        if path == "/":
            return httpx.Response(
                200, text=f"<html><body>{self.theme}<main>Home</main></body></html>"
            )
        if path.startswith("/torrents/download/"):
            number = int(path.rsplit("/", 1)[1])
            if number == RULES_FIRST:
                return httpx.Response(
                    200,
                    text='<div class="alert alert-warning">You must accept the rules before '
                    "downloading.</div>",
                )
            if number not in DOWNLOADS:
                return httpx.Response(404, text="Not Found")
            self.downloads.append(number)
            return httpx.Response(
                200,
                headers={"content-type": "application/x-bittorrent"},
                content=DOWNLOADS[number],
            )
        if path == "/users/me":
            return httpx.Response(
                200,
                text="<dl><dt>Active Warnings</dt><dd><span class='badge'>1</span></dd></dl>",
            )
        return httpx.Response(404, text=json.dumps({"error": "not found"}))
