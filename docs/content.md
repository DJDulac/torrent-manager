# Content identity

Most torrents in a multi-tracker setup are the *same release* seeded to several
trackers. This is how the tool works out which ones, and — the point of the exercise —
which trackers are **missing** content you already hold.

## Why the obvious answers are not good enough

| Signal | What it proves | Why it is not enough |
| --- | --- | --- |
| Same infohash | The same torrent | Cross-seeds have *different* infohashes by design; private trackers set their own source flag |
| Same total size and similar name | Very little | A re-encode that happens to match a size, a repack, a rename — all group wrongly |
| Reading the files and hashing them | Everything | Needs file I/O, which is a non-goal: *"Every byte of file I/O belongs to qBittorrent"* |

The way out is that **a `.torrent` already contains a checksum of its own content** —
the piece hashes — and qBittorrent will hand the `.torrent` over. So content can be
compared exactly, without ever opening a file.

## Three keys, three different strengths

Each is computed once per infohash from the exported `.torrent`.

**`layout_key` — this is what groups.** A digest of the file count and every file size,
sorted. Paths are not hashed at all, so a cross-seed whose release folder was renamed
still matches, which is the normal case. Any file changing size does change it, which is
the repack case.

A single-file torrent additionally commits to its normalised filename. Without that, two
unrelated files of exactly the same size would share a key — and a false merge is the
dangerous direction, because it would claim a tracker holds content it does not.

**`piece_digest` — this is what verifies.** A digest of the piece length and the raw
piece-hash blob. Two torrents with the same digest cover byte-identical data, **proven**.

The caveat is essential and is surfaced everywhere the result appears: **a mismatch
proves nothing.** The same bytes cut into different piece lengths hash differently, and
across trackers they often are. So the UI says `verified identical` or
`same layout, unverified`, and never `different`.

Verification is also *pairwise*, not absolute. Members of a group partition by digest
into **variants**; a member is verified with respect to the members sharing its variant.
A group with one variant and more than one release is fully verified.

**`loose_key` — this only suggests.** A digest of the file count and total size. It never
groups anything. It exists so the group detail can say *"these are related but not
identical"* — the release with one extra file, the resized one, the single file
republished under another name. Those are exactly the differences that get an upload
rejected, so they are worth showing rather than hiding.

### Padding files are excluded, and that is load-bearing

libtorrent optionally inserts `.pad/NNNN` files so each real file starts on a piece
boundary. The same release published without padding therefore has a *different file
list for identical content*. Padding and zero-length entries are stripped before any key
is computed — otherwise the feature would split apart precisely the cross-seeds it
exists to find.

## Where it is stored

`torrent_content`, keyed by **infohash** — not by `(instance_id, infohash)`.

The infohash *is* the hash of the info dictionary, so the file layout and the piece
hashes are functions of it: two instances holding the same torrent would export
byte-identical metadata. Keying per instance copy would redo that work once per copy,
which with heavy cross-seeding is most of the work.

It also means the identity **outlives the mirror**. Locally-owned columns on `torrents`
survive an upsert but not a delete, and the mirror deletes rows whenever a torrent leaves
an instance or an instance is removed and re-added. A separate table costs one indexed
join on a primary key and never re-scans. There is no foreign key on purpose; the nightly
prune collects orphans.

## The scan

One `torrents/export` per infohash, so it is bounded, resumable and pausable.

```console
$ tm content status
$ tm content pause          # stops a scan running inside tm serve, too
$ tm content resume
$ tm content scan --once    # run a batch in the foreground
```

- **The cursor lives in the database.** A restart resumes from it rather than starting
  over; there is no in-memory progress at all, which is what makes resumption correct by
  construction rather than something to test around.
- **Pause is a database row, not process state.** `tm content pause` and `tm serve` are
  separate processes that share only the SQLite file, so an in-process flag would make
  the control silently do nothing — the worst possible failure for a safety valve.
- **Failures are per torrent.** A failed export becomes `retry` with exponential backoff;
  metadata that will never parse becomes `unsupported` and is left alone until something
  re-arms it. One bad torrent never stops the sweep.
- **A sweep that reaches the end wraps around** and drops to the idle interval, so new
  torrents are picked up without a separate mechanism.
- **The export is checked against the hash that was asked for.** An instance returning
  the wrong file would poison a group silently, and the metadata identifies itself, so
  the guard is free.

### What it costs

Bandwidth, not CPU. An export carries the whole piece-hash blob — 20 bytes per piece, so
roughly 80 KB for a 64 GiB torrent at 16 MiB pieces.

| batch / interval | rate | 17k releases | 100k releases |
| --- | --- | --- | --- |
| 10 / 10s | 1/s | 4h 43m | 27h 47m |
| **20 / 5s (default)** | **4/s** | **1h 11m** | **6h 57m** |
| 50 / 5s | 10/s | 28m | 2h 47m |

The default is about 200 KB/s. That is nothing on a LAN and worth slowing down for a
metered seedbox, which is what the cadence setting and the pause control are for.

## "Missing from" — what the denominator is

A group is *missing from* a tracker when that tracker is in the denominator and holds
none of the group's torrents. The denominator is **trackers you already hold a torrent
on, or have declared a policy for**.

Every tracker in the database is the wrong answer: after a Prowlarr sync that is every
indexer Prowlarr knows about, most of which you have no account on, and every group would
show a wall of false "missing" chips. Only trackers with a policy is also wrong — most
operators never fill policies in, so the denominator would usually be empty and the
feature would look broken. The two together cover "I seed here" and "I care about here"
and need no new configuration.

One more subtlety that reaches the UI: a member whose announce list has not been fetched
yet contributes no tracker, which would make a group look falsely missing from
everything. Groups carry an `unattributed` count and the UI shows *attribution pending*
instead of an answer while it is non-zero. Confidently wrong advice in the first hour
after an install would be worse than none.

## What it is for

The point of knowing which trackers are missing a release is to do something about it.
[upload.md](upload.md) covers that half: per-tracker templates, the rewritten `.torrent`,
and the description fields the tool cannot fill in for you.

## Limits

- **Identity is per infohash, so a torrent must be known to an instance** for its content
  to be identified. Nothing is derived from a Prowlarr search result.
- **A torrent with no usable file list** — a v2-only torrent, say — is marked
  `unsupported`. It has no v1 piece hashes to digest.
- **Attribution uses the primary tracker** (`torrents.tracker_id`), so a torrent
  announcing to several trackers counts towards one of them. Private trackers announce to
  one, which is the case this serves.
- **The keys are versioned.** Changing an algorithm bumps `content.Algo`, which makes
  every stored row look unscanned and triggers a re-sweep rather than silently mixing
  keys from two algorithms in one group.
