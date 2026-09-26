"""The error envelope, and the mapping from domain errors onto it.

Every failure leaves the API in the same shape::

    {"error": {"code": "...", "message": "...", "details": {...}}}

The code is stable and machine-readable; the message is for a human. The
request id is always in the details, so a screenshot of an error is enough
to find the log line.
"""

from __future__ import annotations

from typing import Any

from fastapi import Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse

from tm import action as tm_action
from tm import auth, prowlarr
from tm import indexer as tm_indexer
from tm import tmdb as tm_tmdb
from tm import upload as tm_upload
from tm.qbit import BannedError, UnauthorisedError
from tm.sites import SiteError
from tm.store import DuplicateError, InvalidError, NotFoundError, StoreError

__all__ = ["NotImplementedYetError", "ValidationError", "error_response", "install_handlers"]


class ValidationError(Exception):
    """A request the caller could fix."""


class NotImplementedYetError(Exception):
    """A route whose backing module is not ported yet.

    This exists so a half-finished rewrite answers honestly instead of
    404ing, which would look like a routing bug, or 500ing, which would
    look like a crash.
    """


def error_response(
    status: int, code: str, message: str, request: Request, details: dict[str, Any] | None = None
) -> JSONResponse:
    body = dict(details or {})
    request_id = getattr(request.state, "request_id", "")
    if request_id:
        body["request_id"] = request_id
    return JSONResponse(
        status_code=status,
        content={"error": {"code": code, "message": message, "details": body}},
    )


#: Domain error → (status, code). Ordered most specific first; the lookup
#: walks the exception's MRO, so a subclass inherits its parent's mapping.
_MAPPING: list[tuple[type[Exception], int, str]] = [
    (NotFoundError, 404, "not_found"),
    (tm_action.ConfirmationRequired, 422, "confirmation_required"),
    (tm_action.PathNotAllowed, 422, "path_not_allowed"),
    (tm_action.ValidationFailed, 422, "validation"),
    (tm_action.UnknownAction, 422, "validation"),
    (tm_upload.UploadValidation, 422, "validation"),
    (tm_upload.TemplateInvalid, 422, "validation"),
    (tm_indexer.NotConfiguredError, 503, "prowlarr_not_configured"),
    (tm_tmdb.TmdbNotConfigured, 503, "tmdb_not_configured"),
    (tm_tmdb.TmdbError, 502, "tmdb_error"),
    (SiteError, 502, "site_error"),
    (prowlarr.UnauthorisedError, 502, "prowlarr_unauthorised"),
    (prowlarr.ProwlarrError, 502, "prowlarr_error"),
    (DuplicateError, 409, "duplicate"),
    (InvalidError, 422, "validation"),
    (ValidationError, 422, "validation"),
    (auth.WeakPasswordError, 422, "validation"),
    (auth.RateLimitedError, 429, "rate_limited"),
    (auth.CSRFError, 403, "csrf"),
    (auth.NoSessionError, 401, "unauthenticated"),
    (auth.BadPasswordError, 401, "unauthenticated"),
    (auth.NoUserError, 401, "unauthenticated"),
    (UnauthorisedError, 502, "instance_unauthorised"),
    (BannedError, 502, "instance_unauthorised"),
    (NotImplementedYetError, 501, "not_implemented"),
    (StoreError, 500, "internal"),
]


def install_handlers(app: Any) -> None:
    """Register one handler per mapped error, plus a catch-all."""
    from tm import logging as tm_logging

    log = tm_logging.get("api")

    def make(status: int, code: str):
        async def handler(request: Request, exc: Exception) -> JSONResponse:
            if status >= 500:
                log.error(
                    "request failed",
                    error=str(exc),
                    request_id=getattr(request.state, "request_id", ""),
                )
            return error_response(status, code, str(exc), request)

        return handler

    for exc_type, status, code in _MAPPING:
        app.add_exception_handler(exc_type, make(status, code))

    async def request_validation(request: Request, exc: Exception) -> JSONResponse:
        """Body and query validation, in this API's envelope.

        FastAPI's own handler would answer here instead, and it returns a
        different shape (a bare `detail` list) that nothing in the frontend
        reads — and it echoes the offending input back. On `auth/login`
        that means the submitted password appears in the response body, so
        this handler reports the location of each bad field and never its
        value.
        """
        errors = exc.errors() if isinstance(exc, RequestValidationError) else []
        parts = []
        for err in errors:
            where = ".".join(str(x) for x in err.get("loc", ()) if x != "body")
            parts.append(f"{where}: {err.get('msg', 'invalid')}" if where else err.get("msg", ""))
        return error_response(422, "validation", "; ".join(parts) or "invalid request", request)

    app.add_exception_handler(RequestValidationError, request_validation)

    async def catch_all(request: Request, exc: Exception) -> JSONResponse:
        request_id = getattr(request.state, "request_id", "")
        log.error("unhandled error", error=str(exc), request_id=request_id)
        # The message deliberately says nothing about the failure: an
        # unexpected error is exactly the case where the detail is most
        # likely to leak a path, a query or a credential.
        return error_response(500, "internal", f"internal error (request {request_id})", request)

    app.add_exception_handler(Exception, catch_all)
