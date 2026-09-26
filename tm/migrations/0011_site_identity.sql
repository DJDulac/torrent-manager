-- How tm presents itself to tracker sites: the User-Agent and
-- Accept-Language its requests carry. One row; none means tm's own
-- User-Agent. Some sites' login checks bind their token to the browser
-- that loaded the form, or treat an unusual client with suspicion.

CREATE TABLE site_identity (
  id              INTEGER PRIMARY KEY CHECK (id = 1),
  user_agent      TEXT    NOT NULL DEFAULT '',
  accept_language TEXT    NOT NULL DEFAULT ''
);
