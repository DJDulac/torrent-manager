# Overview

## The problem

Running more than one qBittorrent instance is common: one per seedbox, one at home, one
per tracker group, or simply one per disk pool. The moment there is more than one, some
basic questions become tedious:

- Which torrents across *all* instances are at risk of a hit-and-run right now?
- Where is that release actually seeding from?
- What is my total upload on tracker X, across every instance?
- Which torrents are stalled, unregistered, or missing files?
- I want to grab this release — which instance has room, and the right category?

Each qBittorrent Web UI answers these for exactly one instance, and none of them know
anything about trackers beyond an announce URL.

## What Torrent Manager does

1. **Aggregates.** Polls every configured qBittorrent instance and keeps a local SQLite
   mirror of its torrents, so cross-instance sorting, filtering and search are one
   query rather than N round trips.
2. **Attributes.** Joins each torrent to a *tracker* identity, using Prowlarr's indexer
   definitions to map announce hosts to a real tracker name and category taxonomy.
3. **Enforces.** Holds per-tracker policy (minimum seed time, minimum ratio, hit-and-run
   window) and surfaces torrents that violate or are about to violate it.
4. **Searches.** Queries Prowlarr across indexers and grabs a result directly into a
   chosen instance, with category, tags and save path picked at grab time.
5. **Controls.** Fans write actions — start/stop, recheck, reannounce, delete, category,
   tags, move, limits — back out to the owning instance.
7. **Cross-seeds.** Searches the trackers you choose for content you already hold, and
   adds what it finds pointed at your data — proven matches on their own, the others
   once you approve and a recheck agrees. See [cross-seed.md](cross-seed.md).
6. **Organises.** Files what you hold — and a catalogue of what you have tracked — into a
   tracker-style library: categories, one row per title, and for each title which
   trackers have it, which you ignore, and which do not. See [library.md](library.md).

## Non-goals

These are deliberately out of scope. They keep the surface small enough to actually
finish, and each is a separate, mature tool already.

- **Not a media manager.** It never renames, moves or reorganises files. The library
  groups releases into titles and can look them up on TMDB, but only to organise its own
  pages; what is on disk, and where, stays qBittorrent's — and Sonarr's and Radarr's.
  Setting a qBittorrent category from the library skips any torrent for which that
  would move its files.
- **Not an RSS or automation engine.** No auto-download rules; qBittorrent and the *arr
  stack already do this. Torrent Manager is interactive.
- **Not a BitTorrent client.** It never speaks the BitTorrent protocol, never listens for
  peers, and never reads or writes torrent data itself: every byte of it belongs to
  qBittorrent. The one exception is narrow and opt-in — [cross-seed](cross-seed.md), given
  SSH to an instance's storage, lists folders and makes hardlinks in a link folder you
  name; it never modifies, moves or deletes your files, and removes only links it made.
- **Not multi-tenant.** One operator, one account. No roles, no per-user visibility.
- **Not an uploader.** It reads your own stats on a tracker's website when you give it
  an account there — Gazelle and UNIT3D sites, once a day; see
  [trackers.md](trackers.md#your-account-on-the-site) — but it never acts on the site.
  It will *prepare* an upload — title, category, BBCode and a rewritten `.torrent` — and
  you submit it yourself; see [upload.md](upload.md).
- **Not a replacement Web UI.** Deep per-torrent inspection (peer lists, piece maps,
  tracker message detail) stays a click-through to the instance's own UI.

## Design principles

- **The instances are the source of truth.** SQLite is a cache and a history log, never
  authoritative. If the cache is deleted, the next poll rebuilds everything except
  history. State that only exists locally (policies, notes, tags-we-invented) is
  explicitly identified in [the data model](data-model.md).
- **Degrade per instance, not globally.** One unreachable instance must not break the
  page. Its rows go stale-flagged; everything else keeps working.
- **No build step in the frontend.** A contributor with only the project's own toolchain must be able
  to change the UI. This constrains the frontend, and that constraint is accepted.
- **Every write is attributable.** Destructive actions are logged with who, what, which
  instance, and the instance's response.
- **Read-heavy, write-rare.** The UI refreshes constantly and mutates occasionally.
  Optimise the read path; make the write path careful rather than fast.

## Glossary

| Term | Meaning here |
| --- | --- |
| **Instance** | One qBittorrent server, addressed by base URL + credentials. |
| **Tracker** | A site, identified by its announce hosts. Distinct from an announce URL. |
| **Indexer** | Prowlarr's configured entry for a tracker, providing search and categories. |
| **Torrent** | A torrent as it exists *on one instance*, keyed by `(instance, infohash)`. |
| **Release** | One specific upload of something. A Prowlarr search result is one; so is each entry in the library, which may be held, known from an imported catalogue, or both. |
| **Work** | A title in the library — one row of a list — grouping its releases. |
| **Category / subcategory** | The library's two levels. Content is filed only in subcategories; a subcategory's *kind* says what one title is. |
| **Unsorted** | Held releases not filed into a subcategory yet. |
| **Cross-seed** | The same infohash present on more than one instance, or the same content on more than one tracker. |
| **Content group** | Every torrent carrying the same files, whatever each is called. |
| **Prepared upload** | The title, category, description and `.torrent` for a tracker that is missing content you hold. |
| **Hit-and-run** | Failing a tracker's minimum seed time/ratio obligation after grabbing. |
| **Policy** | Locally-defined per-tracker obligations used to compute risk. |
