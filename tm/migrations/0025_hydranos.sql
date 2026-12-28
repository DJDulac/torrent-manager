-- An instance is a qBittorrent server or a Hydranos one, which speaks a
-- qBittorrent-compatible API with a few differences (docs/hydranos.md).
-- A Hydranos torrent also lives in one of its engines — race or hoard —
-- shown beside its category; empty for qBittorrent.

ALTER TABLE instances ADD COLUMN kind TEXT NOT NULL DEFAULT 'qbittorrent';
ALTER TABLE torrents ADD COLUMN engine TEXT NOT NULL DEFAULT '';
