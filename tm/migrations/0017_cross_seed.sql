-- Cross-seed: finding content already held on other trackers, and adding
-- their torrents pointed at the data that is already there.

-- One row: how runs search, what they add on their own, how they label.
CREATE TABLE cross_seed_settings (
  id                 INTEGER PRIMARY KEY CHECK (id = 1),
  -- A match proven byte-identical (same piece hashes) is added without
  -- asking; every other waits for approval.
  auto_proven        INTEGER NOT NULL DEFAULT 1,
  -- Partial matches (files missing or extra) need hardlinks over SSH.
  partial            INTEGER NOT NULL DEFAULT 0,
  partial_threshold  REAL    NOT NULL DEFAULT 0.98,
  small_file_bytes   INTEGER NOT NULL DEFAULT 1048576,
  size_tolerance     REAL    NOT NULL DEFAULT 0.02,
  delay_s            INTEGER NOT NULL DEFAULT 30,
  research_days      INTEGER NOT NULL DEFAULT 7,
  min_size_bytes     INTEGER NOT NULL DEFAULT 52428800,
  -- none | tag | category | both
  label              TEXT    NOT NULL DEFAULT 'tag'
                     CHECK (label IN ('none', 'tag', 'category', 'both')),
  tag                TEXT    NOT NULL DEFAULT 'cross-seed',
  category           TEXT    NOT NULL DEFAULT 'cross-seed'
);
INSERT INTO cross_seed_settings (id) VALUES (1);

-- A run: the trackers it searches and the sources it looks at, chosen when
-- it starts. Its state is a row, so `tm cross-seed pause` in one process
-- stops a run inside `tm serve` in another.
CREATE TABLE cross_seed_runs (
  id           INTEGER PRIMARY KEY,
  state        TEXT    NOT NULL DEFAULT 'running'
               CHECK (state IN ('running', 'paused', 'cancelled', 'done', 'failed')),
  -- JSON: tracker ids, and the source filters.
  trackers     TEXT    NOT NULL DEFAULT '[]',
  filters      TEXT    NOT NULL DEFAULT '{}',
  -- Search again sources searched within the re-search window.
  again        INTEGER NOT NULL DEFAULT 0,
  position     INTEGER NOT NULL DEFAULT 0,
  total        INTEGER NOT NULL DEFAULT 0,
  searched     INTEGER NOT NULL DEFAULT 0,
  skipped      INTEGER NOT NULL DEFAULT 0,
  found        INTEGER NOT NULL DEFAULT 0,
  error        TEXT    NOT NULL DEFAULT '',
  started_at   INTEGER NOT NULL,
  finished_at  INTEGER NOT NULL DEFAULT 0,
  updated_at   INTEGER NOT NULL
);

-- What a run looks at, listed when it starts: one row per content, in the
-- order it is worked through.
CREATE TABLE cross_seed_run_sources (
  run_id       INTEGER NOT NULL REFERENCES cross_seed_runs(id) ON DELETE CASCADE,
  position     INTEGER NOT NULL,
  -- The content: a layout key, or the infohash of a torrent not scanned.
  source_key   TEXT    NOT NULL,
  instance_id  INTEGER NOT NULL,
  infohash     TEXT    NOT NULL DEFAULT '',
  name         TEXT    NOT NULL DEFAULT '',
  size         INTEGER NOT NULL DEFAULT 0,
  -- searched | skipped | failed, with why.
  outcome      TEXT    NOT NULL DEFAULT '',
  detail       TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (run_id, position)
);

-- When a content was last searched on a tracker, for the re-search window.
CREATE TABLE cross_seed_searches (
  source_key   TEXT    NOT NULL,
  tracker_id   INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
  searched_at  INTEGER NOT NULL,
  PRIMARY KEY (source_key, tracker_id)
);

-- A release found on a tracker, compared with what is held.
CREATE TABLE cross_seed_matches (
  id             INTEGER PRIMARY KEY,
  run_id         INTEGER REFERENCES cross_seed_runs(id) ON DELETE SET NULL,
  source_key     TEXT    NOT NULL,
  instance_id    INTEGER NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
  source_hash    TEXT    NOT NULL DEFAULT '',
  source_name    TEXT    NOT NULL DEFAULT '',
  save_path      TEXT    NOT NULL DEFAULT '',
  tracker_id     INTEGER REFERENCES trackers(id) ON DELETE SET NULL,
  guid           TEXT    NOT NULL,
  title          TEXT    NOT NULL DEFAULT '',
  size           INTEGER NOT NULL DEFAULT 0,
  infohash       TEXT    NOT NULL DEFAULT '',
  -- proven | exact | partial | none
  kind           TEXT    NOT NULL DEFAULT 'none',
  renamed        INTEGER NOT NULL DEFAULT 0,
  -- pending | approved | rejected | injecting | checking | seeding | failed | no_match
  state          TEXT    NOT NULL DEFAULT 'pending',
  -- JSON: the file mapping, what is missing, the fraction matched.
  evidence       TEXT    NOT NULL DEFAULT '{}',
  -- The release's .torrent, sealed: it carries a passkey.
  torrent_enc    BLOB,
  error          TEXT    NOT NULL DEFAULT '',
  checking_at    INTEGER NOT NULL DEFAULT 0,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_cross_seed_matches_guid ON cross_seed_matches(guid, instance_id);
CREATE INDEX idx_cross_seed_matches_state ON cross_seed_matches(state);
