-- Which subcategories each tracker takes, set from the tracker's side.
--
-- For a tracker and a subcategory there are three answers:
--
--   allowed   the tracker takes this kind of content: where it is missing,
--             it counts as WITHOUT — somewhere to upload
--   ignored   it does not, or you do not use it for this: IGNORED
--   (no row)  unset: not counted at all, unless the content is already on
--             the tracker, in which case it is WITH
--
-- This replaces category_ignores, which recorded only "ignored" and only
-- from the category's side. Its rows carry over as "ignored"; an ignore set
-- on a top-level category is copied to each of that category's
-- subcategories, since only subcategories hold content.

CREATE TABLE tracker_subcategories (
  tracker_id     INTEGER NOT NULL REFERENCES trackers(id)   ON DELETE CASCADE,
  subcategory_id INTEGER NOT NULL REFERENCES categories(id) ON DELETE CASCADE,
  state          TEXT    NOT NULL,
  PRIMARY KEY (tracker_id, subcategory_id),
  CHECK (state IN ('allowed', 'ignored'))
);
CREATE INDEX idx_tracker_subcategories_sub ON tracker_subcategories(subcategory_id);

CREATE TRIGGER tracker_subcategories_insert BEFORE INSERT ON tracker_subcategories
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'a tracker takes subcategories, not top-level categories');
END;

CREATE TRIGGER tracker_subcategories_update BEFORE UPDATE OF subcategory_id ON tracker_subcategories
WHEN (SELECT parent_id FROM categories WHERE id = NEW.subcategory_id) IS NULL
BEGIN
  SELECT RAISE(ABORT, 'a tracker takes subcategories, not top-level categories');
END;

-- Ignores set on a subcategory.
INSERT OR IGNORE INTO tracker_subcategories (tracker_id, subcategory_id, state)
SELECT i.tracker_id, i.category_id, 'ignored'
FROM category_ignores i JOIN categories c ON c.id = i.category_id
WHERE c.parent_id IS NOT NULL;

-- Ignores set on a top-level category, copied to each subcategory under it.
INSERT OR IGNORE INTO tracker_subcategories (tracker_id, subcategory_id, state)
SELECT i.tracker_id, c.id, 'ignored'
FROM category_ignores i JOIN categories c ON c.parent_id = i.category_id;

DROP TABLE category_ignores;
