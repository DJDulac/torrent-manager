-- Which sites a title's presentation may load images from.
--
-- A description embeds images hosted elsewhere, and showing one sends the
-- viewer's address to that site. Nothing is loaded from a site until it is
-- decided here: allowed, or blocked for good (and no longer asked about).
--
-- `domain` is a site (imgbox.com) covering its subdomains, or an exact host
-- (images2.imgbox.com); the most specific entry decides.

CREATE TABLE image_domains (
  domain     TEXT    PRIMARY KEY,
  state      TEXT    NOT NULL,
  decided_at INTEGER NOT NULL,
  CHECK (state IN ('allowed', 'blocked'))
);
