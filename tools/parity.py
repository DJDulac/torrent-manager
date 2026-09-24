"""Diff this build's JSON against the Go build's, endpoint by endpoint.

This is the check the Python rewrite was accepted against. The frontend is
unchanged, so the Go build's responses *are* the specification: anything
the two disagree on is a bug in the port until argued otherwise.

Both servers run against byte-identical copies of one seeded database, so
a difference cannot come from the data. Volatile fields (timestamps, ids,
counters that advance while the process runs) are masked; everything else
is compared exactly, shape and value.

The Go tree was deleted in the rewrite's first commit, so building it
means going back to the last Go commit::

    git archive 2662a4d | tar -x -C /tmp/go-tree
    (cd /tmp/go-tree && go build -o /tmp/tm-go ./cmd/tm)

    export TM_DATABASE_PATH=/tmp/parity/seed.db
    /tmp/tm-go migrate && /tmp/tm-go demo seed --yes
    printf 'pw\\npw\\n' | /tmp/tm-go user set-password
    cp /tmp/parity/seed.db /tmp/parity/go.db
    cp /tmp/parity/seed.db /tmp/parity/py.db
    cp /tmp/parity/seed.db.key /tmp/parity/go.db.key
    cp /tmp/parity/seed.db.key /tmp/parity/py.db.key

Then run each server against its own copy, with secure cookies off so an
HTTP client keeps its session::

    TM_DATABASE_PATH=/tmp/parity/go.db TM_SERVER_LISTEN=127.0.0.1:18741 \\
      TM_SECURITY_COOKIE_SECURE=false /tmp/tm-go serve &
    TM_DATABASE_PATH=/tmp/parity/py.db TM_SERVER_LISTEN=127.0.0.1:18742 \\
      TM_SECURITY_COOKIE_SECURE=false tm serve &

    python -m tools.parity --password pw

Give both a minute before judging: the risk pass and the content scan run
on a timer, and a server that started later has done less work.

Exit status is 0 when every difference is one of the accepted divergences
below, 1 otherwise.
"""

from __future__ import annotations

import argparse
import contextlib
import re
import sys
import urllib.parse
from typing import Any

import httpx

#: Fields that legitimately differ between two processes: clocks, ids,
#: and counters that advance while a server is up.
VOLATILE = re.compile(
    r"(^|\.)(uptime_seconds|started_at|revision|commit|version|go_version|runtime"
    r"|python_version|db_size_bytes|sessions|sse_clients|request_id|generated_at"
    r"|last_ok_at|last_error_at|checked_at|last_run_at|sweep|sweep_started"
    r"|at|t|ts|created_at|updated_at|duration_ms|elapsed_ms)$"
)

#: Differences that are intended. Each is (path regex, field regex, why) —
#: a field matching both is reported as accepted rather than as a failure.
#: Anything not listed here is a bug.
ACCEPTED: list[tuple[str, str, str]] = [
    (
        r".*",
        r"^app\.(go_version|runtime)$",
        "one `runtime` field replaces `go_version`; the dashboard labelled that row "
        '"Go", so carrying a Python version under the old key printed "Go: Python 3.13"',
    ),
    (
        r"/content/groups",
        r"(^|\.)attribution_pending$",
        "the Go build never sent this: AttributionPending() was a server-side method, "
        "so content.js's two branches reading it were dead. The port sends it, which "
        "makes a written feature work rather than reproducing the omission",
    ),
    (
        r".*",
        r"^error\.message$",
        "message wording. The code and HTTP status match exactly, which is the "
        "machine-readable half; the port's text names what was not found",
    ),
    (
        r".*",
        r"^(<non-json>|error(\..*)?)$",
        "an unmatched /api/ path answers with the error envelope. The Go build fell "
        "through to the static handler and returned the SPA's HTML with a 404",
    ),
    (
        r"/upload$",
        r"^defaults\.(title_format|description)$",
        "templates are Jinja2, not Go text/template — a documented divergence of the "
        "rewrite, recorded in docs/upload.md",
    ),
]


def accepted(path: str, field: str) -> str:
    for path_re, field_re, why in ACCEPTED:
        if re.search(path_re, path) and re.search(field_re, field):
            return why
    return ""


def login(base: str, password: str) -> httpx.Client:
    client = httpx.Client(base_url=base, timeout=30.0)
    client.get("/login")
    response = client.post(
        "/api/v1/auth/login",
        json={"username": "admin", "password": password},
        headers={"x-csrf-token": client.cookies.get("tm_csrf", "")},
    )
    response.raise_for_status()
    return client


def skeleton(node: Any, path: str = "") -> dict[str, str]:
    """Every JSON path in a response, mapped to the type found there."""
    out: dict[str, str] = {}
    if isinstance(node, dict):
        for key, value in node.items():
            out.update(skeleton(value, f"{path}.{key}" if path else key))
    elif isinstance(node, list):
        out[path] = "array"
        # A union over the rows: a field present on only some of them still
        # counts as part of the shape.
        for item in node[:25]:
            out.update(skeleton(item, f"{path}[]"))
    else:
        out[path] = type(node).__name__
    return out


#: Candidate identities for rows in a list, tried in order. A list whose
#: every row carries one of these is compared by identity rather than by
#: position — otherwise one extra row shifts everything after it and the
#: report fills with differences that are really one insertion.
IDENTITIES = (("t", "scope_id"), ("t",), ("instance", "hash"), ("id",), ("key",), ("slug",),
              ("hash",), ("name",), ("tag",), ("category",))


#: Rollup buckets at or after this unix hour are still being written: each
#: server overwrites the bucket it is running in, and the seed fabricates
#: history up to the current hour, so the bucket a server started in holds
#: fabricated numbers until its first pass folds real totals over them. Set
#: from the earlier of the two start times by `main`.
LIVE_AFTER = 0


def identity_of(rows: list[Any]) -> tuple[str, ...] | None:
    if not rows or not all(isinstance(row, dict) for row in rows):
        return None
    for fields in IDENTITIES:
        if all(all(f in row for f in fields) for row in rows):
            keys = [tuple(row[f] for f in fields) for row in rows]
            if len(set(keys)) == len(keys):
                return fields
    return None


def values_differ(a: Any, b: Any, path: str, out: list[str]) -> None:
    if isinstance(a, dict) and isinstance(b, dict):
        for key in sorted(set(a) | set(b)):
            values_differ(a.get(key, "<absent>"), b.get(key, "<absent>"),
                          f"{path}.{key}" if path else key, out)
    elif isinstance(a, list) and isinstance(b, list):
        fields = identity_of(a) or identity_of(b)
        if fields is None:
            if len(a) != len(b):
                out.append(f"{path}: {len(a)} rows vs {len(b)}")
            for i, (x, y) in enumerate(zip(a, b, strict=False)):
                values_differ(x, y, f"{path}[{i}]", out)
            return

        left = {tuple(row[f] for f in fields): row for row in a}
        right = {tuple(row[f] for f in fields): row for row in b}
        # A row only one side has is reported unless it is identified by
        # time: the two processes were up over different spans, so each
        # rolls up buckets the other never saw. That is the clock, not the
        # code — the buckets they share must agree exactly.
        if "t" not in fields:
            for key in sorted(set(left) ^ set(right), key=repr):
                side = "only in Go" if key in left else "only in Py"
                out.append(f"{path}[{fields}={key}]: {side}")
        for key in sorted(set(left) & set(right), key=repr):
            # Skip the buckets still being written; see LIVE_AFTER.
            bucket = key[fields.index("t")] if "t" in fields else None
            if isinstance(bucket, int) and bucket >= LIVE_AFTER:
                continue
            values_differ(left[key], right[key], f"{path}[{fields}={key}]", out)
    elif a != b and not VOLATILE.search(path):
        out.append(f"{path}: GO={a!r:.60} PY={b!r:.60}")


def paths_to_check(go: httpx.Client) -> list[str]:
    """The surface, with ids discovered from the Go side so both are asked
    exactly the same questions."""
    def items(path: str, key: str) -> list[Any]:
        try:
            return [row[key] for row in go.get(path).json().get("items", [])]
        except Exception:
            return []

    paths = [
        "/api/v1/overview", "/api/v1/stats", "/api/v1/stats?range=7d",
        "/api/v1/stats?range=4w", "/api/v1/torrents", "/api/v1/torrents?limit=5",
        "/api/v1/torrents?sort=name&limit=5", "/api/v1/torrents?sort=-size&limit=5",
        "/api/v1/torrents?q=a&limit=5", "/api/v1/torrents?group=active&limit=5",
        "/api/v1/instances", "/api/v1/trackers", "/api/v1/trackers/unattributed",
        "/api/v1/content/scan", "/api/v1/content/groups", "/api/v1/content/groups?limit=5",
        "/api/v1/audit", "/api/v1/audit?limit=5", "/api/v1/prowlarr", "/api/v1/auth/status",
        # Failures are part of the contract too, and were where the port
        # diverged most.
        "/api/v1/torrents/9999/deadbeef", "/api/v1/trackers/nope/usage",
        "/api/v1/torrents?risk=explosive", "/api/v1/stats?range=nope",
        "/api/v1/content/groups/nosuchkey", "/api/v1/nonexistent",
    ]
    for slug in items("/api/v1/trackers", "slug"):
        quoted = urllib.parse.quote(slug)
        paths += [f"/api/v1/trackers/{quoted}/usage",
                  f"/api/v1/trackers/{quoted}/categories",
                  f"/api/v1/trackers/{quoted}/upload"]
    try:
        for row in go.get("/api/v1/torrents?limit=5").json().get("items", []):
            ref = f"{row['instance']}/{row['hash']}"
            paths += [f"/api/v1/torrents/{ref}", f"/api/v1/torrents/{ref}/history",
                      f"/api/v1/torrents/{ref}/history?range=7d"]
    except Exception:
        pass
    for key in items("/api/v1/content/groups?limit=5", "key"):
        paths.append(f"/api/v1/content/groups/{urllib.parse.quote(key)}")
    return paths


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="http://127.0.0.1:18741")
    parser.add_argument("--py", default="http://127.0.0.1:18742")
    parser.add_argument("--password", required=True)
    parser.add_argument("-v", "--verbose", action="store_true",
                        help="also print the accepted divergences")
    args = parser.parse_args()

    go, py = login(args.go, args.password), login(args.py, args.password)

    global LIVE_AFTER
    starts = []
    for client in (go, py):
        with contextlib.suppress(Exception):
            starts.append(int(client.get("/api/v1/overview").json()["app"]["started_at"]))
    if starts:
        LIVE_AFTER = (min(starts) // 3600) * 3600

    def fetch(client: httpx.Client, path: str) -> tuple[int, Any]:
        response = client.get(path)
        try:
            return response.status_code, response.json()
        except ValueError:
            return response.status_code, {"<non-json>": response.text[:200]}

    bugs: list[str] = []
    waived: list[str] = []
    identical = 0

    for path in paths_to_check(go):
        go_status, go_body = fetch(go, path)
        py_status, py_body = fetch(py, path)
        if go_status != py_status:
            bugs.append(f"{path}\n     status {go_status} vs {py_status}")
            continue

        go_shape, py_shape = skeleton(go_body), skeleton(py_body)
        problems, allowed = [], []
        for field in sorted(set(go_shape) ^ set(py_shape)):
            side = "only in Go" if field in go_shape else "only in Py"
            why = accepted(path, field)
            (allowed if why else problems).append(f"{side}: {field}" + (f"  ({why})" if why else ""))
        for field in sorted(set(go_shape) & set(py_shape)):
            if go_shape[field] != py_shape[field] and {go_shape[field], py_shape[field]} != {
                "int", "float"
            }:
                problems.append(f"type differs: {field} ({go_shape[field]} vs {py_shape[field]})")

        deltas: list[str] = []
        values_differ(go_body, py_body, "", deltas)
        for delta in deltas:
            field = delta.split(":", 1)[0]
            why = accepted(path, field)
            (allowed if why else problems).append(delta + (f"  ({why})" if why else ""))

        if problems:
            bugs.append(f"{path}\n     " + "\n     ".join(problems))
        elif allowed:
            waived.append(f"{path}\n     " + "\n     ".join(allowed))
        else:
            identical += 1

    total = identical + len(waived) + len(bugs)
    print(f"{total} endpoints: {identical} identical, {len(waived)} accepted, {len(bugs)} differing")
    if args.verbose and waived:
        print("\naccepted divergences:")
        for entry in waived:
            print(f"  ── {entry}")
    if bugs:
        print("\ndifferences that are not accounted for:")
        for entry in bugs:
            print(f"  ── {entry}")
        return 1
    print("\nno unaccounted differences")
    return 0


if __name__ == "__main__":
    sys.exit(main())
