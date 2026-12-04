# Roadmap

Milestones, in the order they unlock something usable. Each one should leave the project
in a state where it does something worth running, rather than being a layer that only
pays off later.

## M0 — Bootstrap ✅

Documentation only. This repository's current state: the design above, agreed before code
exists so that the first commit is not also the first architecture decision.

## M1 — See everything ✅

The point at which this replaces five browser tabs.

- Config loading, SQLite store, migrations, embedded assets.
- qBittorrent client: login, version probe, `sync/maindata` delta polling.
- Poller pool with per-instance backoff and unreachable state.
- `GET /api/v1/torrents` with filtering, sorting, keyset pagination, FTS search.
- Login, session cookie, argon2id.
- Frontend: app shell, virtualised table, filter bar, URL-as-state.
- `tm serve`, `tm migrate`, `tm config`, `tm user set-password`.

Instances are configured through the UI from day one — there is no file-only phase to
migrate away from later.

## M2 — Live and in control ✅

- SSE hub, subscribed deltas, resync semantics, connection status in the UI.
- Action dispatcher: start, stop, force-start, recheck, reannounce, category, tags,
  limits, auto-TMM.
- Delete with confirmation and audit logging.
- Add torrents: file upload, magnet, target instance, category/tags/save path.
- Move / `set_location` with allowed-path validation.
- Per-torrent detail drawer.
- `tm torrent` and `tm instance` commands.

## M3 — Trackers ✅

- Announce-host attribution, unattributed-host assignment UI.
- Prowlarr connection, indexer sync, categories.
- Tracker policies, risk evaluation, risk filter and badges.
- Delete guard for open obligations.
- Unregistered-torrent detection.
- Per-tracker dashboard.
- `tm tracker`, `tm prowlarr`.

## M4 — Search and grab ✅

- Prowlarr search view: indexer and category scoping, result annotation against local
  torrents, freeleech and seeder display.
- Grab-to-instance with server-side `.torrent` fetch.
- Cross-seed action for same-infohash-other-instance.
- Cross-seed *candidate* surfacing for same-content-other-tracker.

## M5 — History and operations ✅

- `torrent_samples`, `rollup_hourly`, the maintenance/prune pass.
- History graphs in the detail drawer.
- An overview homepage: hero figure, KPI tiles, state and obligation
  distributions, upload-per-hour chart, instance and tracker tables, and the
  process's own facts. See [frontend.md](frontend.md#data-visualisation).
- Per-tracker expansion showing the categories the tracker offers alongside the
  qBittorrent categories and tags actually in use.
- Prometheus metrics, `healthz`/`readyz`.
- `tm doctor`, `tm secret rotate`.
- Audit log view in the UI.

## M6 — Content identity ✅

- A bencode reader wide enough for the file list, the piece hashes and the announce
  URLs, without disturbing the raw-span infohash guarantee.
- Three keys: layout (groups), piece digest (verifies), loose (suggests near misses).
- A pausable, resumable scan, keyed by infohash so a torrent on two instances costs one
  export and a resync costs none.
- A Content view: who holds a release, who is missing it, and what is only *related*.
- `tm content` for the scan and the groups, with `--missing` exiting 2 for cron.

See [content.md](content.md).

## M7 — Preparing uploads ✅

- A bencode **encoder**, so a `.torrent` can be rewritten: announce replaced, source
  flag set, private marked. The info dictionary's raw bytes are spliced through when
  nothing inside changes, so the infohash only moves when that is the intent.
- Per-tracker upload rules as data — templates, source flag, announce URL, minimum
  description — so a new tracker is a form rather than a release.
- Description fields remembered against the *content*, so the second upload of a release
  elsewhere starts filled in.
- A prepared bundle: title, category, BBCode, and the rewritten `.torrent`, with
  warnings that inform and never block.
- `tm upload`, exiting 2 when there is something to check.

It prepares and never submits. See [upload.md](upload.md).

## M8 — Real URLs ✅

- One URL per page, with working Back and Forward.
- Path is the page, query is the filter — so history records navigation and not typing.
- Deep links to a content group, and through the login page via `?next=`.
- The base derived from the module's own URL, so a subpath deployment needs no
  configuration and nothing is templated into the static files.

See [frontend.md](frontend.md#routing).

## M9 — Cross-seed ✅

Once deferred ("getting it wrong re-downloads terabytes"); built so that cannot happen —
nothing starts until a recheck finds all of it. See [cross-seed.md](cross-seed.md).

- Runs over chosen trackers, one search per content, paced, resumable, pausable.
- Proven (piece hashes), exact and renamed matches; partial ones through hardlinks.
- Proven matches added on their own; the rest approved on the Cross-seed page.
- The recheck gate: started at 100%, otherwise removed with the data left alone.
- Storage over SSH (SFTP only): data folders as sources, hardlinks in a link folder.

## Known gaps

Small things the implementation leaves out, as opposed to the deliberate non-goals below:

- **Grabbing from the CLI.** A release's download URL is only known from the search that
  returned it, and that cache lives in the serving process. See [cli.md](cli.md).
- **`max_active` is not enforced**, only stored and displayed. It is a soft cap, and
  deciding what to do when it is exceeded needs an opinion this tool does not have yet.
- **`GET /peers` and `GET /files` are live passthroughs** with no caching and no UI
  beyond the drawer; deep inspection remains a click through to the instance's own UI.
- **Content identity needs a v1 torrent.** A v2-only torrent has no v1 piece hashes to
  digest and is recorded as `unsupported`.
- **Attribution uses the primary tracker**, so a torrent announcing to several trackers
  counts towards one of them. Private trackers announce to one.
- **A prepared upload is not submitted, and not seeded.** After the tracker accepts it,
  download its copy — that one has your passkey — and add that.
- **No mediainfo or screenshots** can be generated, because the tool never reads a file.
  They are fields you paste.

## Deferred

Not planned, with the reason. Revisit only if the reason stops being true.

| Idea | Why not now |
| --- | --- |
| Multi-user with roles | The stated deployment is one operator. Roles touch every query and every endpoint; adding them later to a working single-user app is far cheaper than carrying them through M1–M5. |
| Docker image | The single static binary plus one SQLite file already deploys anywhere. A Dockerfile is ten lines whenever someone wants it, and not a design constraint. |
| Multiple Prowlarr servers | No current need. The schema's single-row `prowlarr` table is the only thing that would change, and by then the requirements would be clearer. |
| Transmission / Deluge / rTorrent support | The client abstraction would have to be designed against a second implementation to be any good, and speculatively generalising `internal/qbit` before that is how bad abstractions happen. |
| RSS / auto-download rules | Explicitly a non-goal. qBittorrent and the *arr stack own this. |
| Submitting an upload automatically | Same reason: it needs a stored site login and a hand-written adapter per tracker. M7 prepares everything up to the submit button, which is the part that does not rot. |
| OpenTelemetry tracing | Histograms plus `request_id`-correlated logs answer the same questions at this scale. |
| Mobile-native app | The web UI is responsive. A second client is a second project. |
