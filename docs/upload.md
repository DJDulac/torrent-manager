# Preparing an upload

[Content grouping](content.md) answers *which trackers are missing a release you
already hold*. This is the other half: producing everything that tracker's upload form
wants.

## It prepares; it never submits

There is no tracker login anywhere in this tool, no stored site password, and no
per-site code. That is the *"No per-site HTML scraping, no bespoke login flows"* line in
[the non-goals](overview.md#non-goals), and it is kept literally: what comes out of a
preparation is a title, a category, a BBCode description and a `.torrent`, which you
paste into the tracker's own form yourself.

The cost is one manual step. What it buys is that adding a tracker is a form rather than
a release, no tracker credential is ever held, and nothing here can break because a site
changed its HTML.

## What it can and cannot fill in

| Filled automatically | Why |
| --- | --- |
| Release name, file list with sizes, total size | Read from the `.torrent` the instance exports |
| Which trackers already hold it | From content grouping |
| The `.torrent` itself, rewritten for the target | See below |

| You paste | Why |
| --- | --- |
| MediaInfo | Needs the actual file, and *"Every byte of file I/O belongs to qBittorrent"* |
| Screenshots | Same |
| NFO, notes | Not derivable from metadata |

**Pasted fields are remembered against the content, not the tracker.** The mediainfo
describes the release, so the second upload of the same release somewhere else starts
already filled in. That is the whole reason `content_drafts` is keyed by layout key.

## The rewritten `.torrent`

The source torrent is exported from an instance that holds it and rewritten:

- **The old announce is always removed**, even when no replacement is configured.
  Shipping a torrent that still announces to the tracker it came from would hand that
  tracker's passkey to whoever downloads it.
- **Your announce URL is written in** when the tracker has one stored. It carries a
  passkey, so it is encrypted at rest exactly like an instance password and is never
  returned by the API. It is optional: most trackers write their own in on upload.
- **The source flag is set** when configured. This is how trackers force an infohash
  unique to them, and it means the prepared torrent is deliberately *a different torrent*
  from the copy you hold — the result says so explicitly.
- **`private` is set** unless you turn it off.

When nothing inside the info dictionary changes, its original bytes are spliced through
untouched — re-encoding would normalise key order and silently change the infohash. When
something does change, the dictionary is re-encoded canonically and the new hash is
reported. The rewriter checks its own output parses back to the hash it claims before
returning it.

The result is **deterministic**: the same inputs always produce the same bytes, which is
why the download endpoint rebuilds rather than caching, and why the infohash shown in the
dialog is the one that downloads.

> **The prepared file is for uploading, not for seeding.** After the tracker accepts it,
> download *its* copy — that one carries your passkey — and add that to an instance.

## Per-tracker rules

Each tracker's rules are a form you fill in once, on its page in Settings → Trackers, or
with `tm upload template set`:

| Field | What it does |
| --- | --- |
| Source flag | `info.source`; changes the infohash, deliberately |
| Announce URL | Written into the prepared torrent; encrypted, never returned |
| Set private | Marks the torrent private |
| Title template | Jinja2 template; blank uses the release name |
| Description template | Jinja2 template producing BBCode; blank uses the built-in default |
| Minimum description | Warns when the rendered description is shorter |
| Upload form URL | A link straight to the tracker's form |
| Rules | Free text, shown at preparation time so it is in front of you |

Templates are [Jinja2](https://jinja.palletsprojects.com/), rendered in a **sandboxed**
environment: a template is data in the database, so it renders what it is handed and
cannot reach anything else.

Available variables: `name` `title` `size` `size_human` `file_count` `files` (each with
`.name` and `.size_human`) `more_files` `mediainfo` `nfo` `screenshots` `notes`
`category` `tracker.name` `source` `private` `piece_length`. Filters: `bytes` `upper`
`lower` `trim`.

```jinja
[b]{{ name }}[/b] — {{ size_human }}
{% for f in files %}[*]{{ f.name }} — {{ f.size_human }}
{% endfor %}
```

A template that will not render is rejected when you save it, not at upload time.

> **Changed from the Go build.** Templates were `text/template` (`{{ .Name }}`) and are
> now Jinja2 (`{{ name }}`). A stored Go-syntax template is detected and refused with the
> specific change to make, rather than rendering `.Name` into a tracker's title field.

**The file list is capped at 200 entries**, largest first, with `more_files` carrying the
remainder. A ten-thousand-file pack would otherwise produce a description no tracker
accepts and nobody reads.

## Warnings

A preparation reports what is worth checking and **never blocks** — you know your tracker
better than this does:

- no announce URL stored, so the torrent has none
- no source flag, so the infohash is unchanged and a tracker requiring a unique one will
  reject it
- the description is shorter than the tracker's minimum
- no mediainfo, which most private trackers require
- no category chosen
- the group's copies could not be proven byte-identical
- related-but-different releases exist, so you may be about to upload the wrong version
- attribution is still pending, so "missing from" may be wrong and the tracker might
  already have it

`tm upload prepare` exits **2** when there are warnings, so a scripted preparation
notices them.

## From the command line

```console
$ tm upload template show gamma
$ tm upload template set gamma --source-flag GAMMA --announce
$ tm upload prepare <group key|instance/hash> --tracker gamma --out ./uploads
```

`prepare` takes a group key or a torrent, because in practice you have a torrent in front
of you rather than a digest. With `--out` it writes the `.torrent`; without, it reports
what it would write.
