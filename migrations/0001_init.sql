-- Initial schema. See docs/data-model.md for the reasoning behind the
-- shapes here, in particular why (instance_id, infohash) is the torrent key
-- and why qBittorrent state strings are stored verbatim.

CREATE TABLE instances (
  id              INTEGER PRIMARY KEY,
  name            TEXT    NOT NULL UNIQUE,
  base_url        TEXT    NOT NULL,
  username        TEXT    NOT NULL,
  password_enc    BLOB    NOT NULL,
  enabled         INTEGER NOT NULL DEFAULT 1,
  poll_interval_s INTEGER NOT NULL DEFAULT 0,
  allowed_paths   TEXT    NOT NULL DEFAULT '[]',
  tls_skip_verify INTEGER NOT NULL DEFAULT 0,
  state           TEXT    NOT NULL DEFAULT 'unknown',
  last_error      TEXT    NOT NULL DEFAULT '',
  last_ok_at      INTEGER NOT NULL DEFAULT 0,
  api_version     TEXT    NOT NULL DEFAULT '',
  app_version     TEXT    NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
);

CREATE TABLE prowlarr (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  base_url     TEXT    NOT NULL,
  api_key_enc  BLOB    NOT NULL,
  enabled      INTEGER NOT NULL DEFAULT 1,
  last_sync_at INTEGER NOT NULL DEFAULT 0,
  last_error   TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE trackers (
  id              INTEGER PRIMARY KEY,
  slug            TEXT    NOT NULL UNIQUE,
  name            TEXT    NOT NULL,
  site_url        TEXT    NOT NULL DEFAULT '',
  prowlarr_id     INTEGER NOT NULL DEFAULT 0,
  prowlarr_synced INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);

-- A host belongs to exactly one tracker, hence the host-only primary key.
CREATE TABLE tracker_hosts (
  host       TEXT    NOT NULL PRIMARY KEY,
  tracker_id INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE
);
CREATE INDEX idx_tracker_hosts_tracker ON tracker_hosts(tracker_id);

CREATE TABLE tracker_policies (
  tracker_id      INTEGER PRIMARY KEY REFERENCES trackers(id) ON DELETE CASCADE,
  min_seed_time_s INTEGER,
  min_ratio       REAL,
  hnr_window_s    INTEGER,
  target_ratio    REAL,
  max_active      INTEGER,
  require_both    INTEGER NOT NULL DEFAULT 0,
  notes           TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE tracker_categories (
  tracker_id INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
  cat_id     INTEGER NOT NULL,
  newznab_id INTEGER NOT NULL DEFAULT 0,
  name       TEXT    NOT NULL,
  parent_id  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (tracker_id, cat_id)
);

CREATE TABLE torrents (
  instance_id    INTEGER NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
  infohash       TEXT    NOT NULL,
  infohash_v2    TEXT    NOT NULL DEFAULT '',
  name           TEXT    NOT NULL,
  size           INTEGER NOT NULL DEFAULT 0,
  progress       REAL    NOT NULL DEFAULT 0,
  state          TEXT    NOT NULL DEFAULT 'unknown',
  state_group    TEXT    NOT NULL DEFAULT 'errored',
  dl_speed       INTEGER NOT NULL DEFAULT 0,
  up_speed       INTEGER NOT NULL DEFAULT 0,
  downloaded     INTEGER NOT NULL DEFAULT 0,
  uploaded       INTEGER NOT NULL DEFAULT 0,
  ratio          REAL    NOT NULL DEFAULT 0,
  eta_s          INTEGER NOT NULL DEFAULT 0,
  added_on       INTEGER NOT NULL DEFAULT 0,
  completion_on  INTEGER NOT NULL DEFAULT 0,
  seeding_time_s INTEGER NOT NULL DEFAULT 0,
  category       TEXT    NOT NULL DEFAULT '',
  tags           TEXT    NOT NULL DEFAULT '',
  save_path      TEXT    NOT NULL DEFAULT '',
  tracker_id     INTEGER REFERENCES trackers(id) ON DELETE SET NULL,
  tracker_msg    TEXT    NOT NULL DEFAULT '',
  unregistered   INTEGER NOT NULL DEFAULT 0,
  risk           TEXT    NOT NULL DEFAULT 'none',
  risk_reason    TEXT    NOT NULL DEFAULT '',
  stale          INTEGER NOT NULL DEFAULT 0,
  trackers_at    INTEGER NOT NULL DEFAULT 0,
  first_seen_at  INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  PRIMARY KEY (instance_id, infohash)
);

CREATE INDEX idx_torrents_infohash ON torrents(infohash);
CREATE INDEX idx_torrents_tracker  ON torrents(tracker_id, risk);
CREATE INDEX idx_torrents_state    ON torrents(state_group);
CREATE INDEX idx_torrents_updated  ON torrents(updated_at);
CREATE INDEX idx_torrents_ratio    ON torrents(ratio);
CREATE INDEX idx_torrents_added    ON torrents(added_on);
CREATE INDEX idx_torrents_trackers_at ON torrents(trackers_at);

CREATE TABLE torrent_trackers (
  instance_id INTEGER NOT NULL,
  infohash    TEXT    NOT NULL,
  url         TEXT    NOT NULL,
  host        TEXT    NOT NULL,
  status      INTEGER NOT NULL DEFAULT 0,
  msg         TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (instance_id, infohash, url),
  FOREIGN KEY (instance_id, infohash) REFERENCES torrents(instance_id, infohash)
    ON DELETE CASCADE
);
CREATE INDEX idx_torrent_trackers_host ON torrent_trackers(host);

CREATE TABLE torrent_samples (
  instance_id INTEGER NOT NULL,
  infohash    TEXT    NOT NULL,
  bucket      INTEGER NOT NULL,
  uploaded    INTEGER NOT NULL,
  downloaded  INTEGER NOT NULL,
  ratio       REAL    NOT NULL,
  up_speed    INTEGER NOT NULL,
  PRIMARY KEY (instance_id, infohash, bucket)
) WITHOUT ROWID;

CREATE TABLE rollup_hourly (
  scope      TEXT    NOT NULL,
  scope_id   INTEGER NOT NULL,
  hour       INTEGER NOT NULL,
  torrents   INTEGER NOT NULL,
  size       INTEGER NOT NULL,
  uploaded   INTEGER NOT NULL,
  downloaded INTEGER NOT NULL,
  PRIMARY KEY (scope, scope_id, hour)
) WITHOUT ROWID;

CREATE TABLE audit_log (
  id          INTEGER PRIMARY KEY,
  at          INTEGER NOT NULL,
  actor       TEXT    NOT NULL,
  action      TEXT    NOT NULL,
  instance_id INTEGER NOT NULL DEFAULT 0,
  targets     TEXT    NOT NULL DEFAULT '[]',
  params      TEXT    NOT NULL DEFAULT '',
  outcome     TEXT    NOT NULL,
  detail      TEXT    NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_audit_at ON audit_log(at DESC);

CREATE TABLE notes (
  instance_id INTEGER NOT NULL,
  infohash    TEXT    NOT NULL,
  body        TEXT    NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (instance_id, infohash)
);

CREATE TABLE app_user (
  id            INTEGER PRIMARY KEY CHECK (id = 1),
  username      TEXT    NOT NULL,
  password_hash TEXT    NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE TABLE sessions (
  token_hash BLOB    PRIMARY KEY,
  created_at INTEGER NOT NULL,
  last_used  INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  user_agent TEXT    NOT NULL DEFAULT '',
  ip         TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_sessions_expiry ON sessions(expires_at);
