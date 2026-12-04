-- Reaching an instance's storage over SSH (SFTP), for cross-seed: data
-- folders to look for on other trackers, and hardlinks for partial
-- matches. Every path is written as qBittorrent sees it; the mappings say
-- where that is on the SSH host.

ALTER TABLE instances ADD COLUMN ssh_host TEXT NOT NULL DEFAULT '';
ALTER TABLE instances ADD COLUMN ssh_port INTEGER NOT NULL DEFAULT 22;
ALTER TABLE instances ADD COLUMN ssh_user TEXT NOT NULL DEFAULT '';
-- The host's key, "ssh-ed25519 AAAA…", recorded on the first successful
-- test and required from then on.
ALTER TABLE instances ADD COLUMN ssh_host_key TEXT NOT NULL DEFAULT '';
-- One "qBittorrent path => host path" per line.
ALTER TABLE instances ADD COLUMN ssh_mappings TEXT NOT NULL DEFAULT '';
-- One folder per line whose entries are looked for on other trackers.
ALTER TABLE instances ADD COLUMN ssh_data_roots TEXT NOT NULL DEFAULT '';
-- Where hardlinks for partial matches go, on the data's filesystem.
ALTER TABLE instances ADD COLUMN ssh_link_dir TEXT NOT NULL DEFAULT '';

-- tm's own SSH key, one for every instance: its public half goes in each
-- host's authorized_keys.
CREATE TABLE ssh_identity (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  private_enc  BLOB    NOT NULL,
  public_key   TEXT    NOT NULL,
  created_at   INTEGER NOT NULL
);
