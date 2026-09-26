-- Your account on a tracker's website, for reading your own stats there:
-- ratio, upload, buffer, bonus points, seeding counts.
--
-- One row per tracker. `engine` is the site software, which decides how
-- tm logs in and where it reads; `auth` is how: an API key, a username and
-- password, or a session cookie pasted from a browser. `secret` holds the
-- key, the password or the cookie, and `session` the cookies a login
-- returned — both sealed like an instance password, never served.

CREATE TABLE tracker_accounts (
  tracker_id      INTEGER PRIMARY KEY REFERENCES trackers(id) ON DELETE CASCADE,
  engine          TEXT    NOT NULL,
  base_url        TEXT    NOT NULL,
  auth            TEXT    NOT NULL,
  username        TEXT    NOT NULL DEFAULT '',
  secret_enc      BLOB,
  session_enc     BLOB,
  enabled         INTEGER NOT NULL DEFAULT 1,
  last_attempt_at INTEGER,
  last_success_at INTEGER,
  last_error      TEXT    NOT NULL DEFAULT '',
  CHECK (engine IN ('gazelle', 'unit3d')),
  CHECK ((engine = 'gazelle' AND auth IN ('api_key', 'password'))
      OR (engine = 'unit3d'  AND auth IN ('password', 'cookie')))
);

-- Every reading, so figures can be followed over time. A figure the site
-- does not show is NULL, never 0.
CREATE TABLE tracker_stats (
  tracker_id     INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
  at             INTEGER NOT NULL,
  uploaded       INTEGER,
  downloaded     INTEGER,
  ratio          REAL,
  required_ratio REAL,
  buffer         INTEGER,
  bonus          REAL,
  seeding        INTEGER,
  leeching       INTEGER,
  hit_and_runs   INTEGER,
  user_class     TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (tracker_id, at)
);
