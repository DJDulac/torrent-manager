-- Same-content cross-seed detection looks up candidates by exact total
-- size before comparing normalised names, so the size lookup must not be
-- a table scan per search result.
CREATE INDEX idx_torrents_size ON torrents(size);
