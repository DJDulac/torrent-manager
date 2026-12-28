# Torrent Manager

A Python service that gives one view — and one control plane — over torrents
spread across several qBittorrent (or [Hydranos](docs/hydranos.md)) instances and several
trackers.

Instead of keeping five qBittorrent Web UIs open in five tabs, Torrent Manager polls
every instance into a local SQLite cache, joins each torrent to the tracker it came
from (via [Prowlarr](https://prowlarr.com/)), and serves a single sortable, filterable
table over a dependency-free web UI. Writes are fanned back out to the right instance.

## Status

**Working.** The backend, the CLI and the web UI are implemented and tested; the
documents below describe what is built. See the [roadmap](docs/roadmap.md) for what is
deliberately left out.

Originally written in Go and ported to Python. The database format is unchanged — an
existing `tm.db` and its `tm.db.key` keep working, with no credential re-entry and no
migration. Two things did change deliberately: upload description templates are now
Jinja2 rather than Go `text/template` (see [upload.md](docs/upload.md)), and FTS5 is a
deployment property rather than a compile-time guarantee (see
[development.md](docs/development.md)).

```console
$ make venv     # create .venv and install
$ make check    # lint, types, tests, frontend parse
```

### In a container

Each release tag publishes an image for amd64 and arm64, and a GitHub release:

```console
$ docker run -d --name tm -p 127.0.0.1:8080:8080 -v tm-data:/data \
    ghcr.io/the-sblah/torrent-manager:latest
$ docker exec -it tm tm user set-password     # the account to sign in with
```

Everything it keeps is in `/data`: the database, its encryption key (made on first run,
next to it — back them up together, or give the key as `TM_SECURITY_SECRET_KEY`), and
the posters. It runs as uid/gid 1000, listens on 8080 inside the container, and is
configured with `TM_` variables — see [configuration.md](docs/configuration.md). Publish
it on loopback or behind a reverse proxy that terminates TLS: it holds every passkey you
own. Its health check is `/api/v1/healthz`.

## Documentation

| Document | What it covers |
| --- | --- |
| [Overview](docs/overview.md) | Goals, non-goals, the problem being solved, glossary |
| [Architecture](docs/architecture.md) | Process layout, packages, polling and write paths |
| [Data model](docs/data-model.md) | SQLite schema, history retention, migrations |
| [Configuration](docs/configuration.md) | YAML bootstrap file, UI-managed settings, secret handling |
| [HTTP API](docs/api.md) | REST endpoints, SSE stream, error envelope, auth |
| [Frontend](docs/frontend.md) | No-build vanilla JS UI, SSE consumption, rendering strategy |
| [Prowlarr integration](docs/prowlarr.md) | Indexer sync, search, categories, grab-to-instance |
| [Trackers & policies](docs/trackers.md) | Tracker identity, ratio goals, hit-and-run risk |
| [Library](docs/library.md) | Categories, titles, WITH / IGNORED / WITHOUT, the Sharewood import, TMDB |
| [Content identity](docs/content.md) | Grouping the same content, the piece-hash proof, the scan |
| [Hydranos](docs/hydranos.md) | Adding a Hydranos server, its engines, what differs from qBittorrent |
| [Cross-seed](docs/cross-seed.md) | Finding held content on other trackers, the recheck gate, SSH and hardlinks |
| [Preparing an upload](docs/upload.md) | Per-tracker templates, the rewritten .torrent, what it will not do |
| [CLI](docs/cli.md) | `tm` subcommands, flags, exit codes |
| [Observability](docs/observability.md) | Logging conventions, Prometheus metrics, health |
| [Development](docs/development.md) | Layout, toolchain, testing, release |
| [Roadmap](docs/roadmap.md) | Milestones and explicitly deferred work |

## At a glance

- **Backend:** Python with [FastAPI](https://fastapi.tiangolo.com/) and asyncio,
  [Typer](https://typer.tiangolo.com/) for the command surface,
  [structlog](https://www.structlog.org/) for structured logs, SQLite for cache + history.
- **Frontend:** static HTML and hand-written ES modules. No Node.js, no bundler, no
  build step — assets ship inside the wheel as package data.
- **Live data:** server-sent events push deltas as the poller observes them.
- **Auth:** one built-in account, argon2id password hash, cookie session.
- **Deployment:** one virtualenv plus one SQLite file, behind TLS.

## Quick start

```console
$ pip install .                     # installs the `tm` console script
$ tm config init > config.yaml      # a commented starter config
$ tm user set-password              # set the single login password
$ tm serve                          # listen on 127.0.0.1:8080, start pollers
```

Then open the UI and add your qBittorrent or Hydranos instances and your Prowlarr server from the
Settings page. `tm doctor` answers "why isn't this working"; `tm demo seed` fills a
throwaway database with fake data if you want to look around first.

Cookies are marked `Secure` by default, so over plain HTTP on a local machine either put
it behind TLS or start it with `TM_SECURITY_COOKIE_SECURE=false`.
