# Hydranos

[Hydranos](https://github.com/Kheopsian/Hydranos) is a BitTorrent client built to seed
very large libraries from one box. tm adds a Hydranos server as an instance like a
qBittorrent one: its torrents are polled into the same table, attributed to trackers, and
acted on, and cross-seed adds to it.

tm speaks to it through its **qBittorrent-compatible API** (`/api/v2`), and through its
native API only where that one falls short. Built from Hydranos 4.4's documentation.

## Adding one

**Settings → Instances → Add instance**, client **Hydranos**, or:

```console
$ tm instance add --kind hydranos --name hoardbox --url http://hoardbox.lan:8199 \
    --username admin --password -
```

- **URL**: its web UI's address — port 8199 unless `[daemon] api_port` says otherwise.
- **Login**: the admin account, or any username with the **API key** (`[daemon] api_key`)
  as the password. The key survives a password change; it is what to give a long-lived
  service.

## Engines

Hydranos seeds from **engines**: **race**, for new releases, and **hoard**, for the
long-term library; extra engines on other machines are named by their id. tm shows a
torrent's engine beside its instance (`hoardbox · hoard`), in its detail panel, and as a
filter — the **All engines** picker appears once a Hydranos instance is set up, and the
API takes `engine=hoard`.

A torrent's **category** stays its real one. Hydranos's qBittorrent API reports an
uncategorised torrent's engine as its category; tm gives it back no category and the
engine as its own field. A categorised torrent's engine is its category's mode (Hydranos
files a category as race or hoard).

## What differs from qBittorrent

| | qBittorrent | Hydranos, in tm |
| --- | --- | --- |
| Polling | Deltas since the last poll | Hydranos sends every torrent each time; tm compares with the last poll and passes on only what moved |
| Version | Its own | `Hydranos <version>` from its health answer; its API says qBittorrent 4.6.0, Web API 2.9.3 — so tm uses the pause/resume names |
| Renaming a file (cross-seed) | `renameFile` | The native `files/rename`, on the stopped torrent — which is how cross-seed adds it |
| Automatic torrent management | On or off | Refused: Hydranos has none |
| File priority 0 (skip a file) | Supported | Hydranos downloads every file — so a **partial** cross-seed match, which leaves files missing, would fetch them: those go through hardlinks, as on qBittorrent |
| Queue position, super-seeding | Supported | Not offered by Hydranos |

A large Hydranos holds a great many torrents, and every poll lists them all. Give such an
instance a longer **poll interval** (Settings → Instances → Edit) — 15 to 30 seconds
rather than the default.

## Limits

- **Tested against a fake** built from Hydranos's documentation, not a live server: a
  difference the documentation does not state shows up as an instance error or a
  failed action, with Hydranos's own message.
- **Per-tracker status** is one value per torrent in Hydranos's qBittorrent API, so a
  torrent with several trackers shows the same status for each.
