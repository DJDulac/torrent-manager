-- FlareSolverr: a headless browser that passes the bot checks (Cloudflare)
-- some trackers put in front of their site, and fetches the page for tm.
-- Its address is set once; each account says whether it goes through it.

ALTER TABLE site_identity ADD COLUMN flaresolverr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE tracker_accounts ADD COLUMN via_flaresolverr INTEGER NOT NULL DEFAULT 0;
