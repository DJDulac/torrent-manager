-- Full-text search over torrent names, kept in sync by triggers.
-- Separate from 0001 so a build without FTS5 can be diagnosed precisely.

CREATE VIRTUAL TABLE torrents_fts USING fts5(
  name,
  instance_id UNINDEXED,
  infohash UNINDEXED,
  tokenize='unicode61'
);

CREATE TRIGGER torrents_fts_ai AFTER INSERT ON torrents BEGIN
  INSERT INTO torrents_fts(rowid, name, instance_id, infohash)
  VALUES (new.rowid, new.name, new.instance_id, new.infohash);
END;

CREATE TRIGGER torrents_fts_ad AFTER DELETE ON torrents BEGIN
  DELETE FROM torrents_fts WHERE rowid = old.rowid;
END;

CREATE TRIGGER torrents_fts_au AFTER UPDATE OF name ON torrents BEGIN
  UPDATE torrents_fts SET name = new.name WHERE rowid = new.rowid;
END;
