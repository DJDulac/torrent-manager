# Trackers & policies

Torrents belong to instances; obligations belong to trackers. Every tracker has its own
rules — seed for 72 hours, keep a 1.0 ratio, don't drop a freeleech grab — and breaking
them costs warnings, ratio, or the account. qBittorrent knows none of this. This is the
half of the problem that no single-instance UI can see.

## Tracker identity

A tracker is identified by its **announce hosts**, not by a URL, a name, or a Prowlarr id.
`tracker_hosts` maps host → tracker, and one tracker may own many hosts. Hosts arrive from
three places:

1. Prowlarr indexer sync (site URLs and known announce URLs).
2. Observed announce URLs on real torrents, matched by registrable domain.
3. Manual assignment in Settings, for anything the first two miss.

Trackers can also exist without Prowlarr — created by hand, with hosts assigned from the
unattributed list. Everything below works the same way for them, minus search and
categories.

## Policy fields

One policy row per tracker. Every field is optional; an empty policy means "no obligations
tracked", and that is the default, because guessing a tracker's rules wrong is worse than
not guessing.

| Field | Meaning |
| --- | --- |
| `min_seed_time_s` | Seeding time required before a torrent may be removed |
| `min_ratio` | Ratio that, once reached, satisfies the obligation regardless of time |
| `hnr_window_s` | Grace period after adding, within which failing to seed counts as a hit-and-run |
| `target_ratio` | Aspiration used for reporting and sorting. Never blocks anything |
| `max_active` | Soft cap on simultaneously active torrents; informational warning |
| `notes` | Free text — the rule in the tracker's own words, and a link to their FAQ |

Most trackers express the obligation as *"seed to 1.0 **or** for 72 hours, whichever comes
first"*. That is `min_ratio: 1.0` plus `min_seed_time_s: 259200`, and the evaluator treats
them as alternatives — satisfying either clears the obligation. A tracker that genuinely
requires both is the rare case; the UI has an explicit `require_both` toggle for it rather
than silently assuming one reading.

## Risk states

`internal/policy` computes one of four states per torrent, stored on the row and
recomputed when the torrent changes, when the policy changes, or hourly (because time
passing alone can change the answer).

| State | Meaning | Rendered |
| --- | --- | --- |
| `none` | No obligation, or obligation satisfied | no badge |
| `watch` | Obligation still open and on track | grey |
| `at_risk` | Obligation open and unlikely to be met — under 25% of the window left with insufficient progress, or not seeding at all | amber |
| `breached` | The window expired unsatisfied, or the torrent was removed inside it | red |

The rules:

```
satisfied  = (min_ratio     != nil && ratio        >= min_ratio)
          || (min_seed_time != nil && seeding_time >= min_seed_time)
open       = !satisfied && (min_ratio != nil || min_seed_time != nil)
breached   = open && now > added_on + hnr_window
at_risk    = open && !breached && (state is paused/errored/stalled with no peers
                                   || remaining_window < 25% && projected_ratio < min_ratio)
```

`projected_ratio` extrapolates from the torrent's recent upload rate over the samples in
`torrent_samples`, which is why history is kept at 5-minute resolution rather than only
as hourly rollups: a 72-hour window needs a believable slope, not two endpoints.

A torrent on an unreachable instance keeps its last computed risk and is marked stale.
Its badge stays visible — an obligation does not pause because monitoring did.

## What the UI does with this

- **A risk filter** on the main table: `risk=at_risk,breached` is the "what needs
  attention right now" view, and it is the first thing worth bookmarking.
- **Delete guard.** Deleting a torrent whose obligation is still open raises a distinct
  confirmation naming the tracker, the time or ratio remaining, and the consequence.
  It does not block the action — sometimes you really do need the disk — but it will not
  let it happen by accident.
- **Per-tracker dashboard.** Torrent count, total size, aggregate ratio, upload over the
  selected range, counts by risk state, and `max_active` usage.
- **Unregistered detection.** Tracker messages matching the usual phrasings
  (`unregistered torrent`, `torrent not found`, `not registered with this tracker`) flag
  the torrent, since these are the rows that are safe to clean up and are otherwise
  invisible until you open each torrent's tracker tab. The matched message is shown
  verbatim next to the flag, because the phrasing varies by tracker software and the
  heuristic can be wrong.

## Cross-seeding

Two distinct things share the name, and the UI keeps them separate:

**Same infohash, several instances.** Detected directly: `COUNT(*) > 1` grouped by
infohash. Shown as a badge with the instance list. This is usually deliberate — the same
torrent seeded from two boxes — and the `cross_seed` action creates it on purpose,
adding the torrent to a second instance pointed at existing data, optionally skipping the
hash check.

**Same content, several trackers.** Different infohash, same files. This is what the
[Content view](content.md) is for: torrents are grouped by their file layout, and a
group is *verified* when its members share piece hashes, which proves the bytes are
identical without reading a single file. A group names the trackers that hold the content
and the ones that are missing it.

The same weaker heuristic — normalised release name and exact total size — still
annotates Prowlarr search results, where there is no local `.torrent` to compare against.

Neither is ever acted on automatically. Getting it wrong means a torrent that fails its
hash check and re-downloads terabytes, so the tool suggests and the operator decides.
The piece-hash proof makes the suggestion much stronger; it does not change who
decides.

## Aggregation

Per-tracker rollups come from `rollup_hourly` with `scope = 'tracker'`, written by the
maintenance pass. Because attribution is cached on the torrent row, "total upload to
Example HD across all five instances over the last 30 days" is one indexed query, not a
fan-out.

What this explicitly does **not** include: your ratio, bonus points or upload credit *as
the tracker sees them*. Those live on the tracker's website and are not in any API this
tool talks to. What is shown is what your instances uploaded, which is closely related but
not identical — trackers count differently, and stale announces drift. The UI labels these
numbers as locally-observed for exactly that reason.
