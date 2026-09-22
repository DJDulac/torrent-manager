# Prowlarr integration

[Prowlarr](https://prowlarr.com/) is the tracker layer. Torrent Manager does not talk to
tracker websites, does not hold tracker logins, and does not ship per-site definitions.
Prowlarr already maintains several hundred indexer definitions and handles their login
flows, rate limits and quirks; duplicating that would be a permanent maintenance cost for
no benefit.

Prowlarr provides three things here:

1. **Tracker identity and taxonomy** — the canonical name, site URL and category tree for
   each tracker, so a torrent's announce host becomes "Example HD / Movies / Remux"
   rather than an opaque hostname.
2. **Search** — one query across selected indexers, returning releases with size, seeders,
   freeleech flags and a download URL.
3. **Grab** — the download URL from which a `.torrent` is fetched and handed to the
   qBittorrent instance of your choosing.

Prowlarr is **optional**. Without it, tracker grouping still works from announce hosts
(with hostnames as names), policies can be set by hand, and the search view is hidden.

## Connection

One Prowlarr server, configured in the UI: base URL plus API key (Prowlarr → Settings →
General). The key travels in an `X-Api-Key` header, never a query string, and is
[encrypted at rest](configuration.md#secrets). Save-time validation calls
`GET /api/v1/health` and `GET /api/v1/indexer`, so a wrong key or URL is reported in the
form.

API base is `/api/v1` on the Prowlarr side. All calls carry a context timeout and are
retried once on a 5xx, never on a 4xx.

## Indexer sync

`POST /api/v1/prowlarr/sync` — run on demand from Settings, and automatically every 12
hours.

For every torrent indexer Prowlarr reports — including ones disabled there, since a
disabled indexer does not mean its torrents stopped seeding and attribution still needs
its announce hosts:

```
GET /api/v1/indexer                    → id, name, protocol, enable, indexerUrls,
                                          capabilities.categories, fields
```

The sync then:

1. **Skips non-torrent indexers.** `protocol: "usenet"` entries are ignored; this tool
   manages torrents.
2. **Upserts a `trackers` row** keyed by a stable slug derived from the indexer's
   `definitionName` (falling back to a slugified `name`). The slug is stable across
   renames so policies survive a tracker rebranding.
3. **Records announce hosts.** `indexerUrls` plus the indexer's configured base URL give
   the site hosts; announce hosts often differ (`announce.example.org` vs
   `example.org`), so observed announce hosts from torrents are merged in as well — see
   *Attribution* below.
4. **Replaces `tracker_categories`** from `capabilities.categories`, keeping both the
   tracker-native id and the normalised Newznab id (2000 Movies, 5000 TV, 3000 Audio,
   7000 Books, 8000 Other…). The native ids matter for searching; the normalised ids
   matter for filtering consistently across trackers.
5. **Never deletes a local tracker** whose Prowlarr indexer disappeared. It is marked
   `prowlarr_synced = 0` and keeps its policy and its torrents, because a disabled
   indexer does not mean the torrents stopped seeding.

Indexers are processed in ascending Prowlarr id, so the conflict rules below resolve the
same way on every run: an unstable winner would flip attribution back and forth.

**Failures are per indexer.** One indexer that cannot be saved is recorded in the result
and skipped; the rest still sync. Aborting the loop instead would mean a single malformed
indexer silently cost you every indexer Prowlarr happened to list after it, which looks
exactly like "that one tracker never syncs". The API answers `207` with a `failed` array
naming each one, the UI lists them in a toast, and `tm prowlarr sync` prints them and
exits `2`.

Two conflicts are reported as warnings rather than resolved silently:

- **Slug collisions.** Two Prowlarr entries for the same tracker — a site and its API
  variant, commonly — share a `definitionName` and therefore a slug. Upserting both would
  merge them into one row where the last to sync wins. The lower Prowlarr id keeps the
  plain slug; the other is stored as `<slug>-<prowlarr id>`.
- **Announce host conflicts.** A host belongs to exactly one tracker. When two indexers
  in the same run claim it, the first keeps it. Reassigning on every sync would flip
  thousands of torrents' attribution back and forth; a genuine move still works, because
  this only guards conflicts *within* a run.

Sync is idempotent; running it twice changes nothing the second time. The outcome is
recorded in `prowlarr.last_error` either way and surfaced in Settings, so a partly failed
run does not leave a stale "last synced" behind. Never fatal to startup.

## Attribution: announce host → tracker

This is the join that makes the whole cross-tracker view work, and it is trickier than it
looks:

- A torrent's announce URL is `https://announce.example.org/abc123passkey/announce`, while
  Prowlarr knows the site as `example.org`. The registrable domain matches, the host does
  not.
- Some trackers announce over several hosts, or via a CDN hostname unrelated to the site.
- Public trackers (`open.tracker.example`) belong to no indexer at all.

The resolution order for an unattributed torrent, per announce URL, best match first:

1. Exact host match in `tracker_hosts`.
2. Registrable-domain match (eTLD+1) against a synced indexer's URLs — recorded as a new
   `tracker_hosts` row so it is exact next time.
3. No match → `tracker_id` stays `NULL` and the host is offered in Settings as
   *"unattributed host, 37 torrents — assign to a tracker?"*. One click, and 37 rows
   resolve.

Attribution runs on the `tracker_refresh` cadence rather than the fast poll, since it
needs `/api/v2/torrents/trackers` per torrent. Once resolved, it is cached in
`torrents.tracker_id`. Multi-tracker torrents keep every announce in
`torrent_trackers`; the *primary* attribution is the first announce with a working status,
which is the one whose rules actually bind you.

## Search

```
GET /api/v1/search?q=&indexer=&cat=&limit=&sort=
```

Proxies to Prowlarr:

```
GET /api/v1/search?query=<q>&indexerIds=<ids>&categories=<ids>&type=search
```

Notes on the proxy:

- **Always scoped.** An unscoped search hits every indexer at once, which is slow and a
  good way to trip tracker rate limits. The UI requires at least one indexer or category,
  defaulting to the indexers you actually have torrents from.
- **`type=search`** (general) by default; `tvsearch`/`moviesearch` are used when the UI
  passes season/episode or IMDb parameters, since those give far better results on
  trackers that support them.
- **Results are annotated locally** before returning: each release is checked against the
  store by infohash (when Prowlarr exposes one) and by normalised name, so the UI can
  label a result *already on seedbox-nl* or *cross-seed candidate — same content, other
  tracker*. This is the single most useful thing this integration adds over Prowlarr's
  own search page.
- **Cached** for 60 seconds per `(query, indexers, categories)` tuple, so paging and
  re-sorting in the UI do not re-hit trackers.
- **Not stored.** Search results are transient; nothing is written to SQLite. A grabbed
  release becomes an ordinary torrent row on the next poll.

Response shape:

```json
{ "items": [{
    "guid": "https://example.org/torrent/12345",
    "title": "Some.Release.2024.2160p.REMUX",
    "tracker": {"slug": "example-hd", "name": "Example HD"},
    "categories": [{"id": 2045, "newznab": 2000, "name": "Movies/Remux"}],
    "size": 64424509440, "seeders": 12, "leechers": 1, "grabs": 340,
    "published_at": 1758300000,
    "infohash": "3f2a…",
    "downloadable": true,
    "flags": ["freeleech"],
    "local": {"present_on": [1], "cross_seed_candidate": true}
  }],
  "indexers_queried": 4, "indexers_failed": [{"id": 7, "error": "timeout"}] }
```

A failed indexer is reported alongside results rather than failing the search — one dead
tracker should not blank the page.

## Grab

The grab path deliberately does **not** use Prowlarr's own "push to download client"
feature. Prowlarr would send the torrent to *its* configured client, but the entire point
of this tool is choosing which of several instances receives it, with the right category,
tags and save path.

So:

1. UI: pick a release, pick a target instance, pick category / tags / save path / paused.
2. `POST /api/v1/torrents` with `release_guid` and `instance`.
3. Server fetches the release's `downloadUrl` from Prowlarr **server-side**, with the API
   key attached. It never reaches the browser: that URL embeds your passkey.
4. The bytes are posted to the chosen instance's `/api/v2/torrents/add` as a file upload.
   A magnet-only release is forwarded as a magnet instead.
5. The audit log records tracker, release title, target instance and outcome.

Save paths are validated against the instance's allowed prefixes before anything is
fetched. If the infohash is already on the target instance, the response reports a
duplicate rather than an error — and if it is on a *different* instance, the UI offers
`cross_seed` instead, which adds it pointing at the existing data with
`skip_checking` optional.

## Failure behaviour

| Condition | Behaviour |
| --- | --- |
| Prowlarr unreachable | Search view shows an error banner; attribution and policies keep working from cached data |
| One indexer fails to save | Recorded in the sync result, the others still sync |
| API key rejected | Settings flags it; sync and search disabled until fixed |
| Indexer times out during search | Listed in `indexers_failed`, other results returned |
| Release's download URL 404s | Grab fails with the tracker's message, nothing added |
| Prowlarr removed entirely | Trackers become `prowlarr_synced = 0`, keep policies and categories, search view hidden |
