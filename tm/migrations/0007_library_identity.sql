-- Two gaps in 0006, found while writing the code that files releases.
--
-- A multi-season pack (Show.S01-S03) has a season range, and 0006 stored
-- one season. A release also needs somewhere to keep a better title than
-- its name, for the parser to prefer.
--
-- A work has to keep answering to every key it has had. Merge "Furiosa" into
-- "Furiosa A Mad Max Saga" and the next release parsed as "Furiosa" must land
-- in the merged work, not recreate the one just merged away; rename a work
-- and releases still parsing to its old title must still find it.
-- works.work_key is the key a work was created with; this table holds every
-- key it answers to, that one included.
--
-- A separate migration rather than an edit to 0006: a database already at
-- version 6 would never see an edited 0006.

ALTER TABLE releases ADD COLUMN season_to INTEGER;

-- A cleaner title than the release name, from an import (La Cale's edited
-- title). Kept on the release, not only on its work, because filing the
-- release again — into another subcategory, after an unsort — has to parse
-- it again, and the hint is the better input.
ALTER TABLE releases ADD COLUMN title_hint TEXT NOT NULL DEFAULT '';

CREATE TABLE work_aliases (
  work_id  INTEGER NOT NULL REFERENCES works(id) ON DELETE CASCADE,
  work_key TEXT    NOT NULL,
  PRIMARY KEY (work_id, work_key)
);
-- The lookup is by key within a subcategory; the subcategory is the work's,
-- joined rather than copied here where it could drift when a work moves.
CREATE INDEX idx_work_aliases_key ON work_aliases(work_key);

INSERT INTO work_aliases (work_id, work_key) SELECT id, work_key FROM works;
