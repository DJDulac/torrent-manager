-- The library: content organised the way a tracker organises it.
--
--   category ── subcategory ── work ── release ─┬─ hashes
--                (has a kind)   one     one      └─ presence
--                               row     upload
--
-- A release is one specific upload. It can be held (tm has a torrent for
-- it), known only from an imported catalogue, or both. A work groups the
-- releases of one title, and how a title is recognised depends on the
-- subcategory's kind: a movie is its title and year, a series is the show.
--
-- Content hangs off a *subcategory* or off nothing (Unsorted), never off a
-- top-level category. Top-level categories are containers; the triggers
-- below make that a property of the database rather than of the code
-- that happens to write to it. See docs/library.md.

CREATE TABLE categories (
  id          INTEGER PRIMARY KEY,
  -- NULL for a top-level category. RESTRICT: a category with subcategories
  -- cannot be deleted out from under them.
  parent_id   INTEGER REFERENCES categories(id) ON DELETE RESTRICT,
  name        TEXT    NOT NULL,
  slug        TEXT    NOT NULL,
  position    INTEGER NOT NULL DEFAULT 0,
  -- How titles in this subcategory are recognised. A top-level category
  -- holds no content, so it has no kind.
  kind        TEXT    NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL DEFAULT 0,
  updated_at  INTEGER NOT NULL DEFAULT 0,
  CHECK ((parent_id IS NULL AND kind = '')
      OR (parent_id IS NOT NULL AND kind IN ('movie', 'series', 'music', 'book', 'generic')))
);

-- Slugs are URL segments: /library/<category>/<subcategory>. Unique among
-- siblings, which is all a two-level URL needs — "movies" exists under both
-- Video and XXX. The top level needs its own index because UNIQUE treats
-- every NULL parent as distinct.
CREATE UNIQUE INDEX idx_categories_top_slug ON categories(slug) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX idx_categories_sub_slug ON categories(parent_id, slug) WHERE parent_id IS NOT NULL;

-- Two levels, no more: a subcategory cannot become a parent, and a
-- category that has subcategories cannot become one.
CREATE TRIGGER categories_depth_insert BEFORE INSERT ON categories
WHEN NEW.parent_id IS NOT NULL
 AND (SELECT parent_id FROM categories WHERE id = NEW.parent_id) IS NOT NULL
BEGIN
  SELECT RAISE(ABORT, 'a subcategory cannot contain subcategories');
END;

CREATE TRIGGER categories_depth_update BEFORE UPDATE OF parent_id ON categories
WHEN NEW.parent_id IS NOT NULL
 AND ((SELECT parent_id FROM categories WHERE id = NEW.parent_id) IS NOT NULL
      OR EXISTS (SELECT 1 FROM categories WHERE parent_id = NEW.id))
BEGIN
  SELECT RAISE(ABORT, 'a subcategory cannot contain subcategories');
END;

-- Trackers that do not take this kind of content: counted as ignored rather
-- than as missing. Set on a top-level category, an ignore applies to every
-- subcategory beneath it.
CREATE TABLE category_ignores (
  category_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
  tracker_id  INTEGER NOT NULL REFERENCES trackers(id)   ON DELETE CASCADE,
  PRIMARY KEY (category_id, tracker_id)
);

-- qBittorrent category names for a subcategory. One is primary — the name
-- tm writes when it sets a torrent's category — and any others are aliases
-- recognised when reading, because the names already in use vary
-- (video-films, video-films.cross, video-films-dl). A qBittorrent name
-- belongs to at most one subcategory, hence the primary key.
CREATE TABLE category_qbit (
  qbit_category  TEXT    PRIMARY KEY,
  subcategory_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
  is_primary     INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX idx_category_qbit_primary ON category_qbit(subcategory_id) WHERE is_primary = 1;
CREATE INDEX idx_category_qbit_sub ON category_qbit(subcategory_id);

-- A work is one title within one subcategory: "Furiosa (2024)" in Movies,
-- "House of the Dragon" in Series. It is always in a subcategory — an
-- Unsorted release has no work at all.
CREATE TABLE works (
  id             INTEGER PRIMARY KEY,
  subcategory_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE RESTRICT,
  kind           TEXT    NOT NULL,
  -- The normalised identity releases are matched on: releases whose parsed
  -- title produces the same key in the same subcategory share a work.
  work_key       TEXT    NOT NULL,
  title          TEXT    NOT NULL,
  year           INTEGER NOT NULL DEFAULT 0,
  tmdb_id        INTEGER NOT NULL DEFAULT 0,
  tmdb_type      TEXT    NOT NULL DEFAULT '',
  -- '' not looked up yet · matched · ambiguous (candidates waiting) · none
  tmdb_state     TEXT    NOT NULL DEFAULT '',
  tmdb_checked_at INTEGER NOT NULL DEFAULT 0,
  overview       TEXT    NOT NULL DEFAULT '',
  poster_path    TEXT    NOT NULL DEFAULT '',
  -- Set by any manual edit. A locked work is never re-derived from release
  -- names, so a rename or a merge sticks.
  locked         INTEGER NOT NULL DEFAULT 0,
  created_at     INTEGER NOT NULL DEFAULT 0,
  updated_at     INTEGER NOT NULL DEFAULT 0,
  UNIQUE (subcategory_id, work_key)
);
CREATE INDEX idx_works_title ON works(subcategory_id, title);
CREATE INDEX idx_works_tmdb  ON works(tmdb_state, kind);

CREATE TRIGGER works_subcategory_insert BEFORE INSERT ON works
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'content belongs to a subcategory, not a top-level category');
END;

CREATE TRIGGER works_subcategory_update BEFORE UPDATE OF subcategory_id ON works
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'content belongs to a subcategory, not a top-level category');
END;

CREATE TRIGGER category_qbit_subcategory_insert BEFORE INSERT ON category_qbit
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'a qBittorrent category maps to a subcategory, not a top-level category');
END;

CREATE TRIGGER category_qbit_subcategory_update BEFORE UPDATE OF subcategory_id ON category_qbit
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'a qBittorrent category maps to a subcategory, not a top-level category');
END;

-- Per-work overrides on top of the category ignores, in either direction:
-- ignored = 1 ignores a tracker for this title only; ignored = 0 counts a
-- tracker the category would otherwise ignore.
CREATE TABLE work_ignores (
  work_id    INTEGER NOT NULL REFERENCES works(id)    ON DELETE CASCADE,
  tracker_id INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
  ignored    INTEGER NOT NULL,
  PRIMARY KEY (work_id, tracker_id)
);

CREATE TABLE releases (
  id           INTEGER PRIMARY KEY,
  -- NULL is Unsorted. A release's subcategory is its work's, and is not
  -- stored twice where the copies could disagree. RESTRICT rather than SET
  -- NULL: unsorting has to clear placed_by too (see the CHECK below), so a
  -- work is emptied deliberately by the store before it is deleted.
  work_id      INTEGER REFERENCES works(id) ON DELETE RESTRICT,
  name         TEXT    NOT NULL,
  size         INTEGER NOT NULL DEFAULT 0,
  -- 0 when unknown: a catalogue entry imported without its .torrent.
  file_count   INTEGER NOT NULL DEFAULT 0,
  -- Joins a release to held content when the infohash differs — a
  -- re-upload with its own source flag is still the same files.
  layout_key   TEXT    NOT NULL DEFAULT '',
  -- Parsed episode position, NULL where the title has none. A season pack
  -- has a season and no episodes.
  season       INTEGER,
  episode_from INTEGER,
  episode_to   INTEGER,
  -- Where the release came from first: held | sharewood
  origin       TEXT    NOT NULL,
  -- Who placed it in its work: manual | legacy | qbit | '' (Unsorted). The
  -- precedence is in that order; an automatic placement never overrides
  -- a manual one.
  placed_by    TEXT    NOT NULL DEFAULT '',
  legacy_id    INTEGER UNIQUE,
  -- When the imported facts about this release were last true.
  synced_at    INTEGER NOT NULL DEFAULT 0,
  created_at   INTEGER NOT NULL DEFAULT 0,
  updated_at   INTEGER NOT NULL DEFAULT 0,
  CHECK (placed_by IN ('', 'manual', 'legacy', 'qbit')),
  CHECK ((work_id IS NULL) = (placed_by = ''))
);
CREATE INDEX idx_releases_work   ON releases(work_id);
CREATE INDEX idx_releases_layout ON releases(layout_key) WHERE layout_key != '';

-- Every infohash known for a release: the one tm holds, and those the
-- catalogue recorded for its other uploads. Held presence is read live by
-- joining this onto torrents, so it is never stale.
CREATE TABLE release_hashes (
  infohash   TEXT    PRIMARY KEY,
  release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
  source     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_release_hashes_release ON release_hashes(release_id);

-- Presence on a tracker known from an import rather than from a torrent tm
-- holds: a snapshot, dated by seen_at.
CREATE TABLE release_presence (
  release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
  tracker_id INTEGER NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
  url        TEXT    NOT NULL DEFAULT '',
  source     TEXT    NOT NULL DEFAULT '',
  seen_at    INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (release_id, tracker_id)
);
CREATE INDEX idx_release_presence_tracker ON release_presence(tracker_id);

-- Descriptions and NFOs carried over from the catalogue.
CREATE TABLE release_texts (
  release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
  kind       TEXT    NOT NULL,
  body       TEXT    NOT NULL,
  PRIMARY KEY (release_id, kind),
  CHECK (kind IN ('sharewood', 'lacale', 'nfo'))
);

-- TMDB access. The key is sealed exactly like an instance password, bound
-- to this row; no row means not configured.
CREATE TABLE tmdb (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  api_key_enc BLOB    NOT NULL,
  language    TEXT    NOT NULL DEFAULT 'fr-FR',
  enabled     INTEGER NOT NULL DEFAULT 1,
  updated_at  INTEGER NOT NULL DEFAULT 0
);

-- Search results that were not a confident match, kept for a manual pick.
CREATE TABLE tmdb_candidates (
  work_id     INTEGER NOT NULL REFERENCES works(id) ON DELETE CASCADE,
  rank        INTEGER NOT NULL,
  tmdb_id     INTEGER NOT NULL,
  tmdb_type   TEXT    NOT NULL,
  title       TEXT    NOT NULL,
  year        INTEGER NOT NULL DEFAULT 0,
  overview    TEXT    NOT NULL DEFAULT '',
  poster_path TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (work_id, rank)
);

-- ── The starting taxonomy ────────────────────────────────────────────────
--
-- From categories.txt. Everything here is editable in Settings → Categories;
-- this is where a fresh install starts, not a fixed list.

INSERT INTO categories (parent_id, name, slug, position, kind) VALUES
  (NULL, 'Applications', 'applications', 0, ''),
  (NULL, 'Audios', 'audios', 1, ''),
  (NULL, 'Ebooks', 'ebooks', 2, ''),
  (NULL, 'Formations', 'formations', 3, ''),
  (NULL, 'Video Games', 'video-games', 4, ''),
  (NULL, 'Video', 'video', 5, ''),
  (NULL, 'XXX', 'xxx', 6, '');

-- Kinds: a title is recognised as a movie, a series, a music release or a
-- book where the name has that structure. XXX Movies is deliberately
-- generic — TMDB excludes adult titles, so the movie kind would only ever
-- produce failed lookups there.
INSERT INTO categories (parent_id, name, slug, position, kind)
SELECT p.id, s.name, s.slug, s.position, s.kind
FROM (
  SELECT 'applications' AS parent, 'Applications Linux' AS name, 'applications-linux' AS slug, 0 AS position, 'generic' AS kind
  UNION ALL SELECT 'applications', 'Applications Mac', 'applications-mac', 1, 'generic'
  UNION ALL SELECT 'applications', 'Applications Smartphone & Tablet', 'applications-smartphone-and-tablet', 2, 'generic'
  UNION ALL SELECT 'applications', 'Applications Windows', 'applications-windows', 3, 'generic'
  UNION ALL SELECT 'audios', 'Karaoke', 'karaoke', 0, 'generic'
  UNION ALL SELECT 'audios', 'Musics', 'musics', 1, 'music'
  UNION ALL SELECT 'audios', 'Podcasts', 'podcasts', 2, 'generic'
  UNION ALL SELECT 'audios', 'Samples', 'samples', 3, 'generic'
  UNION ALL SELECT 'ebooks', 'BDs', 'bds', 0, 'book'
  UNION ALL SELECT 'ebooks', 'Comics', 'comics', 1, 'book'
  UNION ALL SELECT 'ebooks', 'Audio Ebooks', 'audio-ebooks', 2, 'book'
  UNION ALL SELECT 'ebooks', 'Books', 'books', 3, 'book'
  UNION ALL SELECT 'ebooks', 'Mangas', 'mangas', 4, 'book'
  UNION ALL SELECT 'ebooks', 'Press', 'press', 5, 'generic'
  UNION ALL SELECT 'formations', 'Sofware Formations', 'sofware-formations', 0, 'generic'
  UNION ALL SELECT 'formations', 'Video Formations', 'video-formations', 1, 'generic'
  UNION ALL SELECT 'video-games', 'Games Linux', 'games-linux', 0, 'generic'
  UNION ALL SELECT 'video-games', 'Games Mac', 'games-mac', 1, 'generic'
  UNION ALL SELECT 'video-games', 'XBOX 360', 'xbox-360', 2, 'generic'
  UNION ALL SELECT 'video-games', 'Wii', 'wii', 3, 'generic'
  UNION ALL SELECT 'video-games', 'Games Smartphone & Tablet', 'games-smartphone-and-tablet', 4, 'generic'
  UNION ALL SELECT 'video-games', 'Sony PS1', 'sony-ps1', 5, 'generic'
  UNION ALL SELECT 'video-games', 'Games Windows', 'games-windows', 6, 'generic'
  UNION ALL SELECT 'video-games', 'Retrogaming & Emulation', 'retrogaming-and-emulation', 7, 'generic'
  UNION ALL SELECT 'video', 'Documentaries', 'documentaries', 0, 'movie'
  UNION ALL SELECT 'video', 'TV Shows', 'tv-shows', 1, 'series'
  UNION ALL SELECT 'video', 'Movies', 'movies', 2, 'movie'
  UNION ALL SELECT 'video', 'Series', 'series', 3, 'series'
  UNION ALL SELECT 'video', 'Shows & Concerts', 'shows-and-concerts', 4, 'generic'
  UNION ALL SELECT 'video', 'Sports', 'sports', 5, 'generic'
  UNION ALL SELECT 'video', 'Videos-Clips', 'videos-clips', 6, 'generic'
  UNION ALL SELECT 'xxx', 'Ebooks', 'ebooks', 0, 'book'
  UNION ALL SELECT 'xxx', 'Movies', 'movies', 1, 'generic'
  UNION ALL SELECT 'xxx', 'Hentai', 'hentai', 2, 'generic'
  UNION ALL SELECT 'xxx', 'Images', 'images', 3, 'generic'
  UNION ALL SELECT 'xxx', 'Video Games', 'video-games', 4, 'generic'
) s
JOIN categories p ON p.slug = s.parent AND p.parent_id IS NULL;
