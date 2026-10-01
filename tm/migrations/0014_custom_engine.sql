-- A recipe engine, "custom": for a tracker on no known software, a recipe
-- built in the workbench says how to log in, which pages to read and where
-- each figure is. It is stored as JSON beside the account; it holds no
-- secret.
--
-- The table is rebuilt one last time. The engine and its ways in are no
-- longer CHECKed here — the store checks them against the engines this
-- build knows — so the next engine needs no rebuild. The ways in stay
-- checked, since the sealed secret's meaning depends on them.

CREATE TABLE tracker_accounts_new (
  tracker_id       INTEGER PRIMARY KEY REFERENCES trackers(id) ON DELETE CASCADE,
  engine           TEXT    NOT NULL,
  base_url         TEXT    NOT NULL,
  auth             TEXT    NOT NULL,
  username         TEXT    NOT NULL DEFAULT '',
  secret_enc       BLOB,
  session_enc      BLOB,
  enabled          INTEGER NOT NULL DEFAULT 1,
  last_attempt_at  INTEGER,
  last_success_at  INTEGER,
  last_error       TEXT    NOT NULL DEFAULT '',
  via_flaresolverr INTEGER NOT NULL DEFAULT 0,
  recipe           TEXT    NOT NULL DEFAULT '',
  CHECK (engine != ''),
  CHECK (auth IN ('api_key', 'password', 'cookie'))
);

INSERT INTO tracker_accounts_new
SELECT tracker_id, engine, base_url, auth, username, secret_enc, session_enc, enabled,
       last_attempt_at, last_success_at, last_error, via_flaresolverr, ''
FROM tracker_accounts;

DROP TABLE tracker_accounts;
ALTER TABLE tracker_accounts_new RENAME TO tracker_accounts;
