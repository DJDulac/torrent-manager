-- A tracker's own browser identity, instead of the common one: a
-- SiteIdentity as JSON; '' uses the common one.

ALTER TABLE tracker_accounts ADD COLUMN identity TEXT NOT NULL DEFAULT '';
