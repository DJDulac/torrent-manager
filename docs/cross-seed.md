# Cross-seed

Most releases you seed exist on more trackers than the one you got them from. Cross-seed
finds them: it searches the trackers you choose for content you already hold — torrents
on your instances, and folders on their disks — and adds the other tracker's torrent
pointed at the data that is already there. Nothing is downloaded again.

It does what [cross-seed](https://github.com/cross-seed/cross-seed) does, inside the tool
that already knows your torrents, their content and your trackers.

## A run

Start one from the **Cross-seed** page, or with `tm cross-seed run`. You choose:

- **the trackers to search** — any tracker Prowlarr knows;
- **what to look for** — the instances' torrents (all of them, or some instances and
  qBittorrent categories), the data folders of instances with SSH (below), or both;
- whether to search again what was searched lately.

One run goes at a time, worked by `tm serve` in the background: one content, a search, a
pause (30 s by default — trackers dislike being searched fast), the next. Its place is
kept in the database, so a restart picks it up, and **Pause**, **Resume** and **Cancel**
work from the page or the command line.

What a run looks at, and leaves out:

- **One search per content.** A release held on three instances, or under two names, is
  the same content (its `layout_key`, see [content.md](content.md)) and is searched once.
- **Only complete torrents**, and nothing smaller than the minimum size (50 MiB).
- **Not on a tracker that already has it.** A tracker holding any torrent of the same
  content is not searched for it — the "missing from" knowledge of the content page.
- **Not twice in a week.** A content searched on a tracker is not searched there again
  for 7 days, unless the run says so.
- **Data folders' entries that a torrent already covers** are left to that torrent.

For each content, Prowlarr is searched by its name (a single file's without its
extension). Releases of the right size — at most three per tracker, the closest first —
have their `.torrent` fetched and compared. A release compared once is not fetched again.

## Matches

| Kind | What it means | What happens |
| --- | --- | --- |
| **Proven** | The release's piece hashes are yours: byte-identical, cut the same way | Added on its own (Settings can turn that off) — without a recheck when the paths are the same |
| **Exact** | Every file it needs is held, at its size — the same files, or fewer (no sample) | Waits for your approval, then is rechecked |
| **Partial** | Small files are missing (an .nfo, a sample, subtitles), the rest held | Off unless turned on; needs SSH; waits for approval; added through hardlinks |
| **No match** | Anything else | Recorded, so it is not fetched again |

Files pair by size, a tie settled by the closest name; a proven match pairs by position,
which identical piece hashes make safe. Names may differ — a renamed folder, a renamed
file — and the match says which: tm points the new torrent's files at yours.

**Waiting for you** lists what needs a decision, with what was renamed and what is
missing. **Approve** (one, or a selection) or **Reject**; a failed or rejected match can be
tried again.

## Adding, and the recheck that guards it

The rule everything keeps: **nothing starts that could download what you already hold**,
and **nothing tm removes takes data with it**.

1. The release is added to the instance holding the data, at that data's save path,
   with automatic management off (a category never moves anything) and the original
   layout (the instance's "create subfolder" preference cannot shift the paths).
2. **Proven, same paths:** added started, unchecked — byte-identical by proof.
3. **Anything else:** added stopped; its files renamed to yours where they differ; then
   rechecked.
4. When the recheck is done, tm looks at how much of it qBittorrent found:
   - all of it (an exact or renamed match), or what is held (a partial one, less the
     pieces straddling a missing file): **started**, and seeding;
   - less: **removed from qBittorrent, its data untouched**, and the match marked failed
     with what the recheck found.

## Labels

Settings → Cross-seed says how what is added is labelled in qBittorrent: nothing, a tag
(`cross-seed` by default), a category, or both. The category is created on the instance
if it lacks it; it never moves the data — the save path is always the data's own.

## Storage over SSH

Two things need the files themselves rather than qBittorrent: **data folders** — releases
on disk that no torrent holds, an *arr library say — and **partial matches**, which
download their missing files and so must never be pointed at your data. For both, tm
reaches the instance's storage over SSH.

What tm does there is narrow: through **SFTP only** — no shell command ever runs — it
lists folders and file sizes, makes folders and **hardlinks** in the link folder you name,
and removes the links it made itself. It never writes to, moves or deletes your files.

Set it up per instance, in **Settings → Instances → Storage over SSH** (or
`tm instance ssh set`):

1. Add **tm's public key** — shown there, or `tm instance ssh key` — to the SSH user's
   `~/.ssh/authorized_keys` on the host. tm makes one ed25519 key the first time it is
   needed and keeps it encrypted in its database; it uses nothing of yours — no agent, no
   `~/.ssh/config`.
2. Give the **host, port and user**.
3. **Path mappings**, one `qBittorrent path => host path` per line, for when qBittorrent
   runs in a container: what it calls `/downloads` may be `/mnt/pool/downloads` on the
   host. A line without an arrow means the same path on both sides. Every other path in
   these settings is written as qBittorrent sees it.
4. **Data folders**: each one's entries are looked for on other trackers.
5. **Link folder**: where hardlinks go. It must be on the same filesystem as the data —
   a hardlink cannot cross disks — and it is where qBittorrent seeds linked matches from.
6. **Test.** It connects, **records the host's key** — required from then on, as ssh
   itself does: a host presenting another key is refused — and checks each data folder
   and that the link folder takes hardlinks.

With SSH set up:

- **Partial matches** (Settings → Cross-seed, off by default) hardlink every held file
  where the release wants it, in `<link folder>/<tracker>/`, and add the release there:
  what is missing downloads into the link folder, never into your data.
- **Data folder matches** are hardlinked the same way when a link folder is set, so
  qBittorrent seeds from links and your library is never touched; without one, they are
  added at the folder itself.
- A release whose paths would leave the link folder (`../`) is refused. A link already
  there is never replaced. Links made for a match that fails are removed again.

## Settings

| Setting | Default | |
| --- | --- | --- |
| Add proven matches without asking | on | |
| Partial matches | off | needs SSH |
| A partial match holds at least | 98% | of the release's bytes |
| A missing file is at most | 1024 KiB | larger rules a partial match out |
| Size tolerance, partial searches | 2% | exact searches allow 1%, for padding |
| Seconds between searches | 30 | |
| Search a content again after | 7 days | |
| Leave out torrents smaller than | 50 MiB | |
| Label | a tag, `cross-seed` | none, tag, category, or both |

## From the command line

```console
$ tm cross-seed run -t blutopia -t aither                 # tm serve works through it
$ tm cross-seed run -t aither -i seedbox -c tv --data      # one instance, its tv and its data folders
$ tm cross-seed run -t aither --foreground                 # work through it here
$ tm cross-seed status | pause | resume | cancel
$ tm cross-seed matches --state pending
$ tm cross-seed approve 12 13 14
$ tm cross-seed reject 15
$ tm cross-seed settings --label both --category xseed --delay 45
$ tm instance ssh key
$ tm instance ssh set seedbox --host seedbox.example --user tm \
    --map "/downloads => /mnt/pool/downloads" --data-root /downloads/library \
    --link-dir /downloads/cross-seed
$ tm instance ssh test seedbox
```

## Limits

- **Searches go through Prowlarr.** A tracker Prowlarr does not know cannot be searched.
- **A `.torrent` is fetched for each candidate** of the right size. Fetching a `.torrent`
  is not a snatch on the trackers this was built for, but it is a request: the per-run
  limit (three per content and tracker) and the delay keep it modest.
- **Exact and partial matches are only as good as the recheck**, which is why they wait
  for approval and why the recheck decides. Only a proven match skips it.
- **Symlinks in data folders are left out**: what they point at is not that folder's.
- **Hardlinks need one filesystem.** The test says so when the link folder is on another.
