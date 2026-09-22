# Torrent Manager

A single-binary Go service that gives one view — and one control plane — over torrents
spread across several qBittorrent instances and several trackers.

Instead of keeping five qBittorrent Web UIs open in five tabs, Torrent Manager polls
every instance into a local SQLite cache, joins each torrent to the tracker it came
from (via [Prowlarr](https://prowlarr.com/)), and serves a single sortable, filterable
table over a dependency-free web UI. Writes are fanned back out to the right instance.

## Status

**Working.** The backend, the CLI and the web UI are implemented and tested; the
documents below describe what is built. See the [roadmap](docs/roadmap.md) for what is
deliberately left out.

```console
$ go build -o tm ./cmd/tm
$ go test ./...
```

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
| [Content identity](docs/content.md) | Grouping the same content, the piece-hash proof, the scan |
| [Preparing an upload](docs/upload.md) | Per-tracker templates, the rewritten .torrent, what it will not do |
| [CLI](docs/cli.md) | `tm` subcommands, flags, exit codes |
| [Observability](docs/observability.md) | zerolog conventions, Prometheus metrics, health |
| [Development](docs/development.md) | Layout, toolchain, testing, release |
| [Roadmap](docs/roadmap.md) | Milestones and explicitly deferred work |

## At a glance

- **Backend:** Go, [urfave/cli](https://github.com/urfave/cli) for the command surface,
  [zerolog](https://github.com/rs/zerolog) for structured logs, SQLite for cache + history.
- **Frontend:** static HTML and hand-written ES modules. No Node.js, no bundler, no
  build step — assets are embedded in the binary with `go:embed`.
- **Live data:** server-sent events push deltas as the poller observes them.
- **Auth:** one built-in account, argon2id password hash, cookie session.
- **Deployment:** one binary plus one SQLite file, behind TLS.

## Quick start

```console
$ go build -o tm ./cmd/tm
$ ./tm config init > config.yaml    # a commented starter config
$ ./tm user set-password            # set the single login password
$ ./tm serve                        # listen on 127.0.0.1:8080, start pollers
```

Then open the UI and add your qBittorrent instances and your Prowlarr server from the
Settings page. `tm doctor` answers "why isn't this working"; `tm demo seed` fills a
throwaway database with fake data if you want to look around first.

Cookies are marked `Secure` by default, so over plain HTTP on a local machine either put
it behind TLS or start it with `TM_SECURITY_COOKIE_SECURE=false`.
