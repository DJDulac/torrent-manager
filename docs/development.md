# Development

## Toolchain

| Tool | Version | Why |
| --- | --- | --- |
| Go | 1.23+ | Generics, `slices`/`maps`, `log/slog` interop with zerolog |
| SQLite | — | Via `modernc.org/sqlite`; no system library, no cgo |
| `golangci-lint` | latest | Lint gate in CI |
| `gofumpt` | latest | Stricter `gofmt`; the formatter of record |

Explicitly **not** required: Node.js, npm, any bundler. If a contribution needs one, the
answer is no — see [frontend.md](frontend.md).

## Dependencies

Kept small, and each one justified:

| Module | Purpose |
| --- | --- |
| `github.com/rs/zerolog` | Structured logging |
| `github.com/urfave/cli/v3` | Command surface |
| `modernc.org/sqlite` | Pure-Go SQLite driver — keeps `CGO_ENABLED=0` builds working |
| `golang.org/x/crypto` | argon2id, XChaCha20-Poly1305 |
| `golang.org/x/net/publicsuffix` | eTLD+1 for announce-host attribution |
| `github.com/prometheus/client_golang` | Metrics |
| `gopkg.in/yaml.v3` | Config parsing |

Standard library for everything else: `net/http` and its 1.22+ routing patterns (no
router dependency), `database/sql`, `html/template` for the two static pages, `embed`.

New dependencies need a line in the PR explaining what it replaces and why the standard
library is not enough.

## Layout

```
cmd/tm/           main package, CLI wiring only
internal/…        everything else; see architecture.md § Package layout
web/              frontend sources, embedded
migrations/       numbered SQL, embedded
docs/             this documentation
testdata/         recorded API fixtures (qBittorrent, Prowlarr)
```

`internal/` throughout: this is an application, not a library, and nothing here is a
stable public API.

## Common tasks

```console
$ go run ./cmd/tm serve --config ./config.yaml    # run locally
$ go build -o tm ./cmd/tm                         # build
$ go test ./...                                   # test
$ go test -race -count=1 ./...                    # what CI runs
$ gofumpt -l -w . && golangci-lint run            # format and lint
$ go test -run TestGolden -update ./internal/...  # refresh golden files
```

A `Makefile` wraps these, but every one of them is a plain `go` command on purpose — the
Makefile is a convenience, never a requirement.

## Testing

**Unit tests** cover pure logic with no I/O: policy evaluation, announce-host
attribution, delta application, filter-to-SQL translation, formatting. These are the
tests that should be fast and numerous.

**Store tests** run against a real SQLite database in a temp file (not `:memory:` — WAL
behaviour and the busy timeout are part of what is being tested). Each test gets a fresh
database with migrations applied, so migrations are exercised on every run.

**Client tests** run against `httptest.Server` replaying recorded fixtures from
`testdata/`. Fixtures are real responses from qBittorrent and Prowlarr with passkeys,
hostnames and API keys scrubbed. This is where version differences get pinned: there are
fixtures for both the pre-5.0 `pause`/`resume` and the 5.0+ `stop`/`start` endpoint sets,
and the client's version probe is tested against both.

**Integration tests** (`-tags integration`) run against a real qBittorrent in Docker.
Not part of the default `go test ./...`, run in CI on a schedule and before releases.

**What to test carefully**, because these are where the real bugs live:

- Delta application — a `sync/maindata` partial update that removes a field, a
  `full_update` arriving mid-stream, a `rid` reset.
- Action fan-out partial failure — one instance down, the others fine, and the 207 that
  results.
- Policy edge cases — the ratio-or-time alternative, a torrent added before a policy
  existed, clock skew between instance and server.
- Path validation — `allowed_paths` against `../` traversal and symlink-ish prefixes.
- Concurrent writers — `serve` polling while `tm torrent delete` runs.

**Frontend tests** are deliberately minimal: the logic worth testing (filter ↔ URL
round-tripping, delta application, formatting) is factored into modules that run under
`node --test` *if* a contributor happens to have Node — but CI does not require it, and
no test may become a build dependency. The table renderer is verified by hand against a
seeded database; `tm doctor --seed-demo` populates one.

## Style

- Errors wrap with `fmt.Errorf("polling %s: %w", name, err)` and are handled or returned,
  never logged-and-returned (that double-reports).
- Contexts everywhere, with a deadline on every outbound call.
- Exported identifiers in `internal/` still get doc comments; the package is private, the
  reader is not.
- Accept interfaces, return structs. The store's interface is defined by its consumers,
  not by the store.
- No `init()` except for metric registration, no package-level mutable state, no global
  logger.

## Commits and releases

Conventional commits (`feat:`, `fix:`, `doc:`, `refactor:`, `test:`, `chore:`), as the
existing history already does. Tags are `vMAJOR.MINOR.PATCH`.

Releases build static binaries for `linux/amd64`, `linux/arm64`, `darwin/arm64` and
`windows/amd64` with `CGO_ENABLED=0`, embedding version, commit and date via `-ldflags
-X`. A release is one file per platform; the frontend, migrations and docs index are
inside it.
