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


XBTIT_HOME = """<html><body>
<div class="menu"><a href="index.php?page=upload">Upload</a> | <a href="index.php?page=torrents">Download</a>
 | <a href="index.php?page=logout">Logout</a></div>
<table class="lista"><tr><td class="header" colspan="2">Tracker stats</td></tr>
  <tr><td>Total Uploaded</td><td>50.00 TB</td></tr><tr><td>Total Downloaded</td><td>49.10 TB</td></tr></table>
<table class="lista"><tr><td class="header" colspan="2">me</td></tr>
  <tr><td>UL:</td><td>12.34 GB</td></tr><tr><td>DL:</td><td>6.17 GB</td></tr>
  <tr><td>Ratio:</td><td>2.00</td></tr></table>
</body></html>"""

# The control panel, of a French site: its figures win over the home page's.
XBTIT_USERCP = """<html><body><a href="index.php?page=logout">Déconnexion</a>
<table class="lista">
  <tr><td>Envoyé :</td><td>1,50 To</td></tr><tr><td>Reçu :</td><td>750,00 Go</td></tr>
  <tr><td>Ratio :</td><td>2,05</td></tr><tr><td>Seedbonus :</td><td>1 234,5</td></tr>
  <tr><td>En seed :</td><td>42</td></tr><tr><td>En leech :</td><td>1</td></tr>
</table></body></html>"""


class FakeXbtit:
    """An XBTIT site: index.php?page=login with its own field names, cookie
    sessions, a home page whose statistics block carries site totals, and a
    control panel."""

    def __init__(self, *, password: str = "pw") -> None:
        self.password = password
        self.security_code = False
        self.usercp = XBTIT_USERCP
        self.home = XBTIT_HOME
        self.logins = 0
        self.sessions: set[str] = set()
        self.posted: dict[str, str] = {}
        # What stands in front of the site: None, "cloudflare", or "waf" —
        # a firewall refusing requests without a browser's navigation
        # headers.
        self.guard: str | None = None
        self.referer = ""
        self.refused = 0

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def _authed(self, request: httpx.Request) -> bool:
        cookies = dict(
            part.strip().split("=", 1)
            for part in request.headers.get("cookie", "").split(";")
            if "=" in part
        )
        return cookies.get("pass") in self.sessions

    def _login_page(self, error: str = "") -> httpx.Response:
        code = (
            '<img src="captcha.php"><input type="text" name="private_key"> Security code'
            if self.security_code
            else ""
        )
        return httpx.Response(
            200,
            text=f"""<html><body>{f'<span class="error">{error}</span>' if error else ""}
            <form method="post" action="index.php?page=login">
              <input type="hidden" name="returnto" value="index.php">
              <input type="text" name="uid"><input type="password" name="pwd">{code}
              <input type="submit" value="Confirm"></form></body></html>""",
        )

    def handle(self, request: httpx.Request) -> httpx.Response:
        page = request.url.params.get("page", "")
        if self.guard == "cloudflare" and "x-solved-by" not in request.headers:
            self.refused += 1
            return httpx.Response(
                403,
                headers={"server": "cloudflare", "cf-ray": "8a1b2c3d4e5f-CDG"},
                text="<html><head><title>Just a moment...</title></head><body>"
                '<script src="/cdn-cgi/challenge-platform/h/b/orchestrate/chl_page"></script>'
                "</body></html>",
            )
        if self.guard == "waf" and request.headers.get("sec-fetch-mode") != "navigate":
            return httpx.Response(
                403, text="<html><head><title>403 Forbidden - Access denied</title></head></html>"
            )
        if page == "login" and request.method == "GET":
            return self._login_page()
        if page == "login" and request.method == "POST":
            form = {
                k: v[0]
                for k, v in parse_qs(request.content.decode(), keep_blank_values=True).items()
            }
            self.posted = form
            self.referer = request.headers.get("referer", "")
            if form.get("uid") != "me" or form.get("pwd") != self.password:
                return self._login_page("Wrong username or password!")
            self.logins += 1
            token = f"hash{self.logins}"
            self.sessions.add(token)
            return httpx.Response(
                302,
                headers={
                    "location": "https://xbtit.test/index.php",
                    "set-cookie": f"pass={token}; Path=/",
                },
            )
        if not self._authed(request):
            return self._login_page()
        if page == "usercp":
            return httpx.Response(200, text=self.usercp)
        return httpx.Response(200, text=self.home)


class FakeFlareSolverr:
    """FlareSolverr at http://flaresolverr.test, in front of one fake site:
    its "browser" passes the site's bot check, keeps a cookie jar per
    session and follows redirects. ``fail`` makes it give up on the
    challenge, as it does when one cannot be solved."""

    URL = "http://flaresolverr.test"

    def __init__(self, site: object) -> None:
        self.site = site
        self.fail = False
        self.jars: dict[str, dict[str, str]] = {}
        self.destroyed: list[str] = []
        self.commands: list[str] = []

    def transport(self) -> httpx.MockTransport:
        """Both hosts: FlareSolverr's, and the site's — reached directly,
        its bot check refuses."""

        def route(request: httpx.Request) -> httpx.Response:
            if request.url.host == "flaresolverr.test":
                return self.handle(request)
            return self.site.handle(request)  # type: ignore[attr-defined]

        return httpx.MockTransport(route)

    def handle(self, request: httpx.Request) -> httpx.Response:
        if request.url.path == "/":
            return httpx.Response(200, json={"msg": "FlareSolverr is ready!", "version": "3.3.21"})
        command = json.loads(request.content)
        cmd = command["cmd"]
        self.commands.append(cmd)
        if cmd == "sessions.create":
            self.jars[command["session"]] = {}
            return httpx.Response(200, json={"status": "ok", "session": command["session"]})
        if cmd == "sessions.destroy":
            self.destroyed.append(command["session"])
            return httpx.Response(200, json={"status": "ok"})
        if self.fail:
            return httpx.Response(
                500,
                json={
                    "status": "error",
                    "message": "Error: Error solving the challenge. Timeout after 60.0 seconds.",
                },
            )
        jar = self.jars.setdefault(command.get("session", ""), {})
        for cookie in command.get("cookies") or []:
            jar[cookie["name"]] = cookie["value"]
        method = "POST" if cmd == "request.post" else "GET"
        url = command["url"]
        body = command.get("postData", "").encode()
        for _ in range(5):
            headers = {"x-solved-by": "flaresolverr"}
            if jar:
                headers["cookie"] = "; ".join(f"{k}={v}" for k, v in jar.items())
            if method == "POST":
                headers["content-type"] = "application/x-www-form-urlencoded"
            answer = self.site.handle(httpx.Request(method, url, headers=headers, content=body))  # type: ignore[attr-defined]
            for raw in answer.headers.get_list("set-cookie"):
                name, _, rest = raw.partition("=")
                jar[name.strip()] = rest.split(";", 1)[0]
            if answer.status_code in (301, 302, 303):
                url = str(httpx.URL(url).join(answer.headers["location"]))
                method, body = "GET", b""
                continue
            break
        return httpx.Response(
            200,
            json={
                "status": "ok",
                "solution": {
                    "url": url,
                    "status": answer.status_code,
                    "headers": {"content-type": "text/html; charset=utf-8"},
                    "response": answer.text,
                    "cookies": [{"name": k, "value": v, "path": "/"} for k, v in jar.items()],
                    "userAgent": "Mozilla/5.0 (X11; Linux x86_64) HeadlessChrome",
                },
            },
        )


PASSKEY = "0123456789abcdef0123456789abcdef"


class FakeCustomSite:
    """A tracker on no known software, TBDev-like: a search form before the
    login form, odd field names, the profile under the user's id — linked
    from the home page — and figures in a <dl> and a table."""

    def __init__(self, *, password: str = "pw") -> None:
        self.password = password
        self.logins = 0
        self.sessions: set[str] = set()
        self.guard: str | None = None
        self.refused = 0

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def _authed(self, request: httpx.Request) -> bool:
        cookies = dict(
            part.strip().split("=", 1)
            for part in request.headers.get("cookie", "").split(";")
            if "=" in part
        )
        return cookies.get("pass") in self.sessions

    def handle(self, request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if self.guard == "cloudflare" and "x-solved-by" not in request.headers:
            self.refused += 1
            return httpx.Response(403, headers={"server": "cloudflare"}, text="Just a moment...")
        if path == "/login.php":
            return httpx.Response(
                200,
                text="""<html><head><title>Login</title></head><body>
                <form action="browse.php"><input type="text" name="search"></form>
                <form method="post" action="takelogin.php">
                  <input type="hidden" name="returnto" value="/index.php">
                  <input type="text" name="nick"><input type="password" name="pass_word">
                  <input type="submit" value="Log in"></form></body></html>""",
            )
        if path == "/takelogin.php" and request.method == "POST":
            form = {
                k: v[0]
                for k, v in parse_qs(request.content.decode(), keep_blank_values=True).items()
            }
            if form.get("nick") != "me" or form.get("pass_word") != self.password:
                return httpx.Response(
                    200, text='<div class="error">Username or password incorrect</div>'
                )
            self.logins += 1
            token = f"h{self.logins}"
            self.sessions.add(token)
            return httpx.Response(
                302,
                headers={
                    "location": "https://custom.test/index.php",
                    "set-cookie": f"pass={token}; Path=/",
                },
            )
        if not self._authed(request):
            return httpx.Response(302, headers={"location": "https://custom.test/login.php"})
        if path == "/index.php":
            return httpx.Response(
                200,
                text="""<html><head><title>Home</title></head><body>
                <a href="logout.php">Logout</a> <a href="userdetails.php?id=7">me</a>
                <table><tr><td>Total uploaded</td><td>99.00 TB</td></tr></table></body></html>""",
            )
        if path == "/userdetails.php" and (
            request.url.params.get("id") == "7" or request.url.params.get("name") == "me"
        ):
            return httpx.Response(
                200,
                text=f"""<html><head><title>me</title></head><body><a href="logout.php">Logout</a>
                <dl><dt>Uploaded</dt><dd>1.21 TB</dd><dt>Downloaded</dt><dd>400.00 GB</dd>
                  <dt>Seedbonus</dt><dd>5,432.1</dd><dt>Joined</dt><dd>2021-03-04</dd></dl>
                <table><tr><td>Share ratio</td><td>3.103</td></tr>
                  <tr><td>Hit &amp; Runs</td><td>2</td></tr></table>
                <p>Passkey: {PASSKEY}</p></body></html>""",
            )
        return httpx.Response(404, text="Not found")


class FakeMam:
    """MyAnonamouse's /jsonLoad.php: a mam_id it made lets you in, and each
    answer sets a fresh one; with ``rotating``, the one used stops working."""

    def __init__(self, *, mam_id: str = "pasted-mam-id", rotating: bool = False) -> None:
        self.valid = {mam_id}
        self.rotating = rotating
        self.issued = 0
        self.seen: list[str] = []
        self.summary: dict[str, object] = {
            "leeching": {"name": "Leeching", "count": 1, "red": False},
            "sSat": {"name": "Seeding, Satisfied", "count": 40, "red": False},
            "seedUnsat": {"name": "Seeding, Unsatisfied", "count": 3, "red": False},
            "seedHnr": {"name": "Seeding in HnR period", "count": 2, "red": False},
            "inactHnr": {"name": "Inactive, HnR", "count": 1, "red": True},
            "inactSat": {"name": "Inactive, Satisfied", "count": 9, "red": False},
        }
        self.uploaded = 3 * TIB
        self.downloaded = 2 * TIB

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handle)

    def handle(self, request: httpx.Request) -> httpx.Response:
        if request.url.path != "/jsonLoad.php":
            return httpx.Response(404, text="not found")
        cookies = dict(
            part.strip().split("=", 1)
            for part in request.headers.get("cookie", "").split(";")
            if "=" in part
        )
        mam_id = cookies.get("mam_id", "")
        self.seen.append(mam_id)
        if mam_id not in self.valid:
            return httpx.Response(403, text="<html><title>403 Forbidden</title></html>")
        if self.rotating:
            self.valid.discard(mam_id)
        self.issued += 1
        fresh = f"fresh%2B{self.issued}"
        self.valid.add(fresh)
        body: dict[str, object] = {
            "classname": "Power User",
            "downloaded": "2.00 TiB",
            "downloaded_bytes": self.downloaded,
            "ratio": f"{self.uploaded / self.downloaded:.2f}" if self.downloaded else "∞",
            "seedbonus": 9269,
            "uid": 1,
            "uploaded": "3.00 TiB",
            "uploaded_bytes": self.uploaded,
            "username": "me",
            "wedges": 10,
        }
        if "snatch_summary" in request.url.params:
            body["snatch_summary"] = self.summary
        return httpx.Response(
            200,
            json=body,
            headers={
                "set-cookie": f"mam_id={fresh}; Max-Age=1296000; path=/; "
                "domain=.myanonamouse.test; secure; SameSite=Lax"
            },
        )
