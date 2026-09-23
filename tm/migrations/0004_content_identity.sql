-- Content identity: which torrents carry the same content, and how sure we
-- are. See docs/content.md for the reasoning behind the keys.
--
-- Keyed by infohash, not by (instance_id, infohash). The infohash *is* the
-- hash of the info dictionary, so the file layout and the piece hashes are
-- functions of it: two instances holding the same torrent would export
-- byte-identical metadata. Keying per instance copy would re-do that work
-- once per copy, which with heavy cross-seeding is most of the work.
--
-- It also means the identity outlives the mirror. Locally-owned *columns*
-- on `torrents` survive an upsert but not a delete, and the mirror deletes
-- rows whenever a torrent leaves an instance or an instance is removed and
-- re-added. A separate table costs one indexed join and never re-scans.
--
-- There is deliberately no foreign key: an orphaned row is ~150 bytes and
-- the nightly prune collects it.

CREATE TABLE torrent_content (
  infohash     TEXT    PRIMARY KEY,

  -- ok          identity computed
  -- retry       a transient failure; next_attempt_at says when to try again
  -- unsupported nothing retryable — no file list, or no piece hashes
  status       TEXT    NOT NULL DEFAULT 'ok',
  -- The key algorithm version. A bump makes every row look unscanned
  -- rather than silently mixing keys from two algorithms.
  algo         INTEGER NOT NULL DEFAULT 0,

  layout_key   TEXT    NOT NULL DEFAULT '',
  loose_key    TEXT    NOT NULL DEFAULT '',
  piece_digest TEXT    NOT NULL DEFAULT '',
  piece_length INTEGER NOT NULL DEFAULT 0,
  file_count   INTEGER NOT NULL DEFAULT 0,

  -- The content's true total, from the .torrent. Deliberately not
  -- torrents.size, which is the size of the *selected* files: a partially
  -- selected torrent would key against the wrong number.
  content_size INTEGER NOT NULL DEFAULT 0,
  private      INTEGER NOT NULL DEFAULT 0,
  base_name    TEXT    NOT NULL DEFAULT '',

  attempts        INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT    NOT NULL DEFAULT '',
  scanned_at      INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX idx_content_layout ON torrent_content(layout_key);
CREATE INDEX idx_content_loose  ON torrent_content(loose_key);
CREATE INDEX idx_content_retry  ON torrent_content(status, next_attempt_at);

-- Scan state, persisted for two reasons: a restart must resume where it
-- stopped rather than re-exporting everything, and `tm content pause` has
-- to stop a scan running inside a separate `tm serve` process — the two
-- share only this file.
CREATE TABLE content_scan (
  id            INTEGER PRIMARY KEY CHECK (id = 1),
  cursor        TEXT    NOT NULL DEFAULT '',
  paused        INTEGER NOT NULL DEFAULT 0,
  sweep         INTEGER NOT NULL DEFAULT 0,
  sweep_started INTEGER NOT NULL DEFAULT 0,
  last_run_at   INTEGER NOT NULL DEFAULT 0,
  scanned_total INTEGER NOT NULL DEFAULT 0,
  updated_at    INTEGER NOT NULL DEFAULT 0
);
INSERT INTO content_scan (id, updated_at) VALUES (1, 0);
