-- Headers of your own, added to every request to a tracker site after the
-- browser identity's: one "Name: value" per line.

ALTER TABLE site_identity ADD COLUMN extra_headers TEXT NOT NULL DEFAULT '';
