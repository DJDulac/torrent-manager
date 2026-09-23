"""Assembling a prepared upload: title, description, category and a
rewritten .torrent.

Everything a tracker's own upload form wants — and nothing is ever
submitted. The operator pastes the result in themselves.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any

from tm import logging as tm_logging
from tm import torrentfile
from tm.models import ContentDraft, TorrentRef, TrackerRef, UploadTemplate
from tm.qbit import Config as QbitConfig
from tm.qbit import Pool
from tm.store import ContentGroupDetail, Store
from tm.upload.template import (
    DEFAULT_DESCRIPTION,
    DEFAULT_TITLE,
    TemplateInvalid,
    release_from,
    render,
)

__all__ = ["PrepareRequest", "Result", "Service", "TorrentInfo", "UploadValidation", "filename_for"]

MAX_FILENAME = 120


class UploadValidation(Exception):
    """A request the operator can fix."""


@dataclass(slots=True)
class PrepareRequest:
    """Asks for one prepared upload."""

    layout_key: str = ""
    tracker: str = ""
    #: Optionally picks which member to build the .torrent from. Left
    #: empty, the service picks a reachable one.
    source: TorrentRef | None = None
    draft: ContentDraft = field(default_factory=ContentDraft)
    #: The tracker-native category id, as a string so an empty value is
    #: distinguishable from zero.
    category: str = ""
    save_draft: bool = False


@dataclass(slots=True)
class TorrentInfo:
    """Describes the .torrent that will be handed over."""

    filename: str = ""
    size_bytes: int = 0
    infohash: str = ""
    previous_infohash: str = ""
    infohash_changed: bool = False
    source_flag: str = ""
    has_announce: bool = False

    def as_json(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "filename": self.filename,
            "size_bytes": self.size_bytes,
            "infohash": self.infohash,
            "previous_infohash": self.previous_infohash,
            "infohash_changed": self.infohash_changed,
            "has_announce": self.has_announce,
        }
        if self.source_flag:
            out["source_flag"] = self.source_flag
        return out


@dataclass(slots=True)
class Result:
    """Everything the tracker's upload form needs."""

    tracker: TrackerRef = field(default_factory=TrackerRef)
    title: str = ""
    description: str = ""
    category: str = ""
    upload_url: str = ""
    rules: str = ""
    torrent: TorrentInfo = field(default_factory=TorrentInfo)
    source: TorrentRef | None = None
    #: Worth knowing before submitting. They never block: the operator
    #: knows their tracker better than this does.
    warnings: list[str] = field(default_factory=list)

    def as_json(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "tracker": self.tracker.model_dump(),
            "title": self.title,
            "description": self.description,
            "torrent": self.torrent.as_json(),
            "warnings": self.warnings,
        }
        if self.category:
            out["category"] = self.category
        if self.upload_url:
            out["upload_url"] = self.upload_url
        if self.rules:
            out["rules"] = self.rules
        if self.source is not None:
            out["source"] = self.source.model_dump()
        return out


def filename_for(name: str, tracker_slug: str) -> str:
    """Name the .torrent handed over, scoped by tracker so two prepared
    uploads of one release do not overwrite each other."""
    safe = "".join(
        char if (char.isascii() and char.isalnum()) or char in "._-" else "." for char in name
    )
    base = safe.strip(".") or "release"
    return f"{base[:MAX_FILENAME]}.{tracker_slug}.torrent"


class Service:
    """Assembles prepared uploads."""

    def __init__(self, store: Store, clients: Pool, timeout: float, version: str) -> None:
        self.store = store
        self.clients = clients
        self.timeout = timeout
        self.version = version
        self._log = tm_logging.get("upload")

    async def prepare(self, request: PrepareRequest) -> Result:
        """Build everything but the bytes.

        The .torrent itself comes from :meth:`torrent`, which is
        deterministic — the infohash reported here is the one that
        downloads.
        """
        group, tracker, template = await self._resolve(request)
        out = Result(tracker=tracker, upload_url=template.upload_url, rules=template.rules)

        source, data, meta = await self._source_torrent(group, request.source)
        out.source = source

        release = release_from(meta, tracker)
        release.category = request.category
        release.mediainfo = request.draft.mediainfo
        release.nfo = request.draft.nfo
        release.screenshots = request.draft.screenshots
        release.notes = request.draft.notes
        release.source = [on.name for on in group.group.on]

        # The title renders first so the description can refer to it.
        title = request.draft.title.strip()
        if not title:
            try:
                title = render("title", template.title_format.strip() or DEFAULT_TITLE, release)
            except TemplateInvalid as err:
                raise UploadValidation(str(err)) from err
        release.title = title
        out.title = title

        try:
            out.description = render(
                "description", template.description.strip() or DEFAULT_DESCRIPTION, release
            )
        except TemplateInvalid as err:
            raise UploadValidation(str(err)) from err
        out.category = request.category

        rewritten = self._rewrite(data, template)
        out.torrent = TorrentInfo(
            filename=filename_for(release.name, tracker.slug),
            size_bytes=len(rewritten.data),
            infohash=rewritten.infohash,
            previous_infohash=rewritten.previous_infohash,
            infohash_changed=rewritten.info_changed,
            source_flag=template.source_flag,
            has_announce=bool(template.announce_url),
        )
        out.warnings = _warnings(group, template, out, request)

        if request.save_draft:
            draft = request.draft
            draft.layout_key = request.layout_key
            await self.store.save_content_draft(draft)
        return out

    async def torrent(self, request: PrepareRequest) -> tuple[bytes, str]:
        """Produce the .torrent bytes.

        It repeats the export rather than caching what :meth:`prepare`
        built: a rewrite is deterministic, so the bytes are identical and
        there is no cache to go stale or grow.
        """
        group, tracker, template = await self._resolve(request)
        _, data, meta = await self._source_torrent(group, request.source)
        rewritten = self._rewrite(data, template)
        return rewritten.data, filename_for(meta.name, tracker.slug)

    async def _resolve(
        self, request: PrepareRequest
    ) -> tuple[ContentGroupDetail, TrackerRef, UploadTemplate]:
        """Load the group, the target tracker and its rules."""
        if not request.layout_key.strip() or not request.tracker.strip():
            raise UploadValidation("a group and a tracker are required")

        group = await self.store.content_group(request.layout_key)
        tracker_row = await self.store.get_tracker(request.tracker)
        tracker = TrackerRef(slug=tracker_row.slug, name=tracker_row.name)
        template = await self.store.upload_template(request.tracker)
        if not template.enabled:
            raise UploadValidation(f"uploads to {tracker_row.name} are turned off")
        return group, tracker, template

    async def _source_torrent(
        self, group: ContentGroupDetail, want: TorrentRef | None
    ) -> tuple[TorrentRef, bytes, torrentfile.Meta]:
        """Pick a member to build from and export it.

        Preference order: what the caller asked for, then a member whose
        instance is actually reachable, then anything. A member on a down
        instance cannot be exported, and failing over is better than
        failing.
        """
        if not group.torrents:
            raise UploadValidation("this group has no members to build from")

        candidates: list[TorrentRef] = []
        fallback: list[TorrentRef] = []
        if want is not None and want.hash:
            candidates.append(want)
        for member in group.torrents:
            if want is not None and member.instance == want.instance and member.hash == want.hash:
                continue
            (fallback if member.stale else candidates).append(member.ref)
        candidates += fallback

        last_error: Exception | None = None
        for candidate in candidates:
            try:
                data = await self._export(candidate)
                return candidate, data, torrentfile.parse_meta(data)
            except Exception as err:
                last_error = err
                self._log.debug(
                    "export failed; trying another member",
                    instance=candidate.instance,
                    error=str(err),
                )
        raise UploadValidation(
            f"exporting a source torrent: {last_error or 'no member could be exported'}"
        )

    async def _export(self, ref: TorrentRef) -> bytes:
        instance = await self.store.get_instance(ref.instance)
        if instance.undecryptable:
            raise UploadValidation(f"{instance.name}: stored password cannot be decrypted")
        client = await self.clients.get(
            instance.id,
            QbitConfig(
                base_url=instance.base_url,
                username=instance.username,
                password=instance.password,
                tls_skip_verify=instance.tls_skip_verify,
                timeout=self.timeout,
            ),
        )
        return await client.export(ref.hash)

    def _rewrite(self, data: bytes, template: UploadTemplate) -> torrentfile.Rewritten:
        options = torrentfile.RewriteOptions(
            source=template.source_flag,
            created_by=f"torrent-manager {self.version}",
        )
        if template.announce_url:
            options.announce = [template.announce_url]
        if template.set_private:
            options.private = True
        # The source torrent's own bytes are what gets rewritten. Re-encoding
        # a parsed Meta would not reproduce the original info dictionary, and
        # the whole point of the splice is that it does.
        return torrentfile.rewrite(data, options)


def _warnings(
    group: ContentGroupDetail,
    template: UploadTemplate,
    result: Result,
    request: PrepareRequest,
) -> list[str]:
    """What is worth saying before someone submits.

    None of them block: the operator knows their tracker better than this
    does.
    """
    out: list[str] = []
    if not template.announce_url:
        out.append(
            "No announce URL stored for this tracker, so the .torrent has none. Most "
            "trackers add their own on upload; if yours does not, paste your announce URL "
            "into the tracker's upload settings here."
        )
    if not template.source_flag:
        out.append(
            "No source flag set, so the infohash is unchanged. Trackers that require a "
            "unique infohash will reject this."
        )
    if template.min_description > 0 and len(result.description) < template.min_description:
        out.append(
            f"The description is {len(result.description)} characters; this tracker wants "
            f"at least {template.min_description}."
        )
    if not request.draft.mediainfo:
        out.append(
            "No mediainfo. Most private trackers require it, and this tool cannot generate "
            "it — it never reads your files."
        )
    if not request.category:
        out.append("No category chosen.")
    if group.group.attribution_pending:
        out.append(
            f"{group.group.unattributed} copy/copies in this group have not been attributed "
            'yet, so "missing from" may be wrong — this tracker might already have it.'
        )
    if not group.group.verified and group.group.hashes > 1:
        out.append(
            "The copies of this content could not be proven byte-identical (different piece "
            "lengths). The file layout matches, but check before uploading."
        )
    if group.related:
        out.append(
            f"{len(group.related)} related release(s) differ slightly from this one — an "
            "extra file, a resized one. Make sure you are uploading the version you mean."
        )
    return out
