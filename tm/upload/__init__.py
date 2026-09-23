"""Preparing an upload to a tracker that is missing content you hold.

It prepares and never submits: no tracker login, no per-site code. Each
tracker's rules are data an operator fills in once.
"""

from tm.upload.prepare import (
    PrepareRequest,
    Result,
    Service,
    TorrentInfo,
    UploadValidation,
    filename_for,
)
from tm.upload.template import (
    DEFAULT_DESCRIPTION,
    DEFAULT_TITLE,
    File,
    Release,
    TemplateInvalid,
    human_bytes,
    release_from,
    render,
    validate,
)

__all__ = [
    "DEFAULT_DESCRIPTION",
    "DEFAULT_TITLE",
    "File",
    "PrepareRequest",
    "Release",
    "Result",
    "Service",
    "TemplateInvalid",
    "TorrentInfo",
    "UploadValidation",
    "filename_for",
    "human_bytes",
    "release_from",
    "render",
    "validate",
]
