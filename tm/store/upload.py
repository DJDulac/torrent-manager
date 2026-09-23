"""Per-tracker upload rules, and the description fields remembered per release."""

from __future__ import annotations

from tm import secret
from tm.models import ContentDraft, UploadTemplate
from tm.store.base import NotFoundError, StoreBase, StoreError, now

__all__ = ["UploadQueries"]


class UploadQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    # ── Per-tracker templates ────────────────────────────────────────────

    async def upload_template(self, slug: str) -> UploadTemplate:
        """Read a tracker's upload rules.

        A tracker with none configured yields a zero template rather than
        NotFound: every caller wants "what are this tracker's rules", and
        "none set" is an answer.
        """
        out = UploadTemplate(tracker=slug, enabled=True, set_private=True)
        row = await self.fetch_one(
            """SELECT u.tracker_id, u.enabled, u.title_format, u.description, u.source_flag,
                      u.set_private, u.announce_enc, u.min_description, u.default_category,
                      u.upload_url, u.rules, u.updated_at
               FROM tracker_uploads u
               JOIN trackers k ON k.id = u.tracker_id
               WHERE k.slug = ?""",
            (slug,),
        )
        if row is None:
            return out

        out.enabled = bool(row[1])
        out.title_format = row[2] or ""
        out.description = row[3] or ""
        out.source_flag = row[4] or ""
        out.set_private = bool(row[5])
        out.min_description = row[7] or 0
        out.default_category = row[8] or 0
        out.upload_url = row[9] or ""
        out.rules = row[10] or ""
        out.updated_at = row[11] or 0

        announce = row[6]
        if self.box is not None and announce:
            out.announce_set = True
            try:
                out.announce_url = self.box.open(announce, secret.ad("upload", row[0]))
            except secret.UndecryptableError:
                # Same treatment as an undecryptable instance password: the
                # template stays editable, it just cannot be used as-is.
                out.undecryptable = True
        return out

    async def upload_templates(self) -> dict[str, UploadTemplate]:
        rows = await self.fetch_all(
            "SELECT k.slug FROM tracker_uploads u JOIN trackers k ON k.id = u.tracker_id"
        )
        return {row[0]: await self.upload_template(row[0]) for row in rows}

    async def set_upload_template(self, template: UploadTemplate) -> None:
        """Store a tracker's rules.

        An empty announce URL keeps whatever is stored, so the UI never has
        to round-trip the passkey.
        """
        if self.box is None:
            raise StoreError("store: no encryption key available")

        tracker_id = await self.fetch_value(
            "SELECT id FROM trackers WHERE slug = ?", (template.tracker,)
        )
        if tracker_id is None:
            raise NotFoundError(f"no tracker {template.tracker!r}")

        if template.announce_url:
            announce = self.box.seal(template.announce_url, secret.ad("upload", tracker_id))
        else:
            # Keep what is there. A caller that wants it gone clears it with
            # clear_upload_announce, so "leave blank to keep" cannot
            # silently delete a passkey.
            announce = await self.fetch_value(
                "SELECT announce_enc FROM tracker_uploads WHERE tracker_id = ?",
                (tracker_id,),
                default=None,
            )

        await self.execute(
            """INSERT INTO tracker_uploads (tracker_id, enabled, title_format, description,
                   source_flag, set_private, announce_enc, min_description, default_category,
                   upload_url, rules, updated_at)
               VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
               ON CONFLICT(tracker_id) DO UPDATE SET
                   enabled=excluded.enabled, title_format=excluded.title_format,
                   description=excluded.description, source_flag=excluded.source_flag,
                   set_private=excluded.set_private, announce_enc=excluded.announce_enc,
                   min_description=excluded.min_description,
                   default_category=excluded.default_category,
                   upload_url=excluded.upload_url, rules=excluded.rules,
                   updated_at=excluded.updated_at""",
            (
                tracker_id,
                template.enabled,
                template.title_format,
                template.description,
                template.source_flag,
                template.set_private,
                announce,
                template.min_description,
                template.default_category,
                template.upload_url,
                template.rules,
                now(),
            ),
        )
        self.bump_revision()

    async def clear_upload_announce(self, slug: str) -> None:
        """Remove a stored announce URL. Explicit, never implied."""
        await self.execute(
            """UPDATE tracker_uploads SET announce_enc = NULL, updated_at = ?
               WHERE tracker_id IN (SELECT id FROM trackers WHERE slug = ?)""",
            (now(), slug),
        )
        self.bump_revision()

    # ── Remembered description fields ────────────────────────────────────

    async def content_draft(self, layout_key: str) -> ContentDraft:
        """What was typed about a release last time.

        A missing draft is an empty one, not an error.
        """
        out = ContentDraft(layout_key=layout_key)
        row = await self.fetch_one(
            """SELECT title, mediainfo, nfo, screenshots, notes, updated_at
               FROM content_drafts WHERE layout_key = ?""",
            (layout_key,),
        )
        if row is None:
            return out
        out.title, out.mediainfo, out.nfo = row[0] or "", row[1] or "", row[2] or ""
        out.screenshots, out.notes, out.updated_at = row[3] or "", row[4] or "", row[5] or 0
        return out

    async def save_content_draft(self, draft: ContentDraft) -> None:
        """Remember the description fields for a release.

        An empty draft deletes the row rather than storing blanks.
        """
        if draft.empty:
            await self.execute(
                "DELETE FROM content_drafts WHERE layout_key = ?", (draft.layout_key,)
            )
            return
        await self.execute(
            """INSERT INTO content_drafts
                   (layout_key, title, mediainfo, nfo, screenshots, notes, updated_at)
               VALUES (?,?,?,?,?,?,?)
               ON CONFLICT(layout_key) DO UPDATE SET
                   title=excluded.title, mediainfo=excluded.mediainfo, nfo=excluded.nfo,
                   screenshots=excluded.screenshots, notes=excluded.notes,
                   updated_at=excluded.updated_at""",
            (
                draft.layout_key,
                draft.title,
                draft.mediainfo,
                draft.nfo,
                draft.screenshots,
                draft.notes,
                now(),
            ),
        )

    async def prune_orphan_drafts(self) -> int:
        """Drop drafts whose content is no longer held."""
        return await self.execute(
            """DELETE FROM content_drafts WHERE layout_key NOT IN (
                   SELECT layout_key FROM torrent_content WHERE layout_key != '')"""
        )
