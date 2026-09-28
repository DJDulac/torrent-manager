-- XBTIT joins the site engines: a username and password, or a session
-- cookie. The engine and its ways in are CHECKed in the table itself,
-- which SQLite cannot alter, so the table is rebuilt with every account
-- carried over as it is.

CREATE TABLE tracker_accounts_new (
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
  CHECK (engine IN ('gazelle', 'unit3d', 'xbtit')),
  CHECK ((engine = 'gazelle' AND auth IN ('api_key', 'password'))
      OR (engine = 'unit3d'  AND auth IN ('password', 'cookie'))
      OR (engine = 'xbtit'   AND auth IN ('password', 'cookie')))
);

INSERT INTO tracker_accounts_new
SELECT tracker_id, engine, base_url, auth, username, secret_enc, session_enc, enabled,
       last_attempt_at, last_success_at, last_error
FROM tracker_accounts;

DROP TABLE tracker_accounts;
ALTER TABLE tracker_accounts_new RENAME TO tracker_accounts;
