"""Process logging.

Logs go to stderr, always: data goes to stdout, so piping
``tm torrent list -o json`` into ``jq`` works with any log level set.

The field names are the ones the Go build used — ``component``,
``request_id``, ``error`` — because ``docs/observability.md`` documents them
and someone's log queries depend on them.
"""

from __future__ import annotations

import logging
import sys
from typing import Any

import structlog

from tm.config import Log

# trace has no stdlib equivalent; zerolog had one, and the config still
# accepts it, so it maps to the most verbose level Python offers.
_LEVELS = {
    "trace": logging.DEBUG,
    "debug": logging.DEBUG,
    "info": logging.INFO,
    "warn": logging.WARNING,
    "error": logging.ERROR,
}


def configure(cfg: Log, no_color: bool = False) -> structlog.stdlib.BoundLogger:
    """Configure structlog and return the root logger."""
    level = _LEVELS.get(cfg.level, logging.INFO)

    console = cfg.format == "console"
    if cfg.format == "auto":
        console = sys.stderr.isatty()

    processors: list[Any] = [
        structlog.contextvars.merge_contextvars,
        structlog.stdlib.add_log_level,
        structlog.processors.TimeStamper(fmt="%H:%M:%S" if console else "iso"),
        structlog.processors.StackInfoRenderer(),
        structlog.processors.format_exc_info,
    ]
    if cfg.include_caller:
        processors.append(
            structlog.processors.CallsiteParameterAdder(
                {
                    structlog.processors.CallsiteParameter.FILENAME,
                    structlog.processors.CallsiteParameter.LINENO,
                }
            )
        )
    processors.append(
        structlog.dev.ConsoleRenderer(colors=not no_color)
        if console
        else structlog.processors.JSONRenderer()
    )

    structlog.configure(
        processors=processors,
        wrapper_class=structlog.make_filtering_bound_logger(level),
        logger_factory=structlog.PrintLoggerFactory(file=sys.stderr),
        cache_logger_on_first_use=True,
    )

    # uvicorn and httpx log through the stdlib; route them to stderr at the
    # same level so one `--log-level debug` covers the whole process.
    logging.basicConfig(stream=sys.stderr, level=level, format="%(message)s", force=True)
    for noisy in ("uvicorn.access", "httpx", "httpcore"):
        logging.getLogger(noisy).setLevel(max(level, logging.WARNING))

    return structlog.get_logger()


def get(component: str) -> structlog.stdlib.BoundLogger:
    """Return a logger bound to a component name, as ``log.With().Str(
    "component", …)`` did in the Go build."""
    return structlog.get_logger().bind(component=component)
