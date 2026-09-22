-- Preparing an upload to a tracker that is missing content you hold.
--
-- The tool prepares; it never submits. There is no tracker login here and
-- no per-site code: each tracker's rules are data an operator fills in
-- once, so a new tracker is a form rather than a release. See
-- docs/upload.md.

CREATE TABLE tracker_uploads (
  tracker_id      INTEGER PRIMARY KEY REFERENCES trackers(id) ON DELETE CASCADE,
  enabled         INTEGER NOT NULL DEFAULT 1,

  -- A Go template rendered against the release. Empty means the built-in
  -- default, so a tracker works before anyone has written one.
  title_format    TEXT    NOT NULL DEFAULT '',
  description     TEXT    NOT NULL DEFAULT '',

  -- info.source, which trackers use to force an infohash unique to them.
  -- Setting it changes the infohash, deliberately.
  source_flag     TEXT    NOT NULL DEFAULT '',
  set_private     INTEGER NOT NULL DEFAULT 1,

  -- The tracker's announce URL for this account. It carries a passkey, so
  -- it is encrypted at rest exactly like an instance password, and it is
  -- never returned by the API.
  announce_enc    BLOB,

  min_description INTEGER NOT NULL DEFAULT 0,
  default_category INTEGER NOT NULL DEFAULT 0,
  upload_url      TEXT    NOT NULL DEFAULT '',
  rules           TEXT    NOT NULL DEFAULT '',
  updated_at      INTEGER NOT NULL
);

-- What you typed last time, keyed by content rather than by tracker: the
-- mediainfo and the screenshots describe the release, so the second upload
-- of the same release to another tracker should not ask again.
CREATE TABLE content_drafts (
  layout_key  TEXT PRIMARY KEY,
  title       TEXT NOT NULL DEFAULT '',
  mediainfo   TEXT NOT NULL DEFAULT '',
  nfo         TEXT NOT NULL DEFAULT '',
  screenshots TEXT NOT NULL DEFAULT '',
  notes       TEXT NOT NULL DEFAULT '',
  updated_at  INTEGER NOT NULL
);
