"""The SQLite database: the only package in the project that contains SQL.

``Store`` is composed from one mixin per subject area rather than being one
very long class, which keeps each file about the size of the Go file it
replaces. Every mixin derives from :class:`~tm.store.base.StoreBase`, so the
connection pool, the transaction helper and the revision counter are shared.
"""

from __future__ import annotations

from tm.store.auth import AuthQueries, Session, User
from tm.store.base import (
    DuplicateError,
    Migration,
    NotFoundError,
    SchemaStatus,
    StoreBase,
    StoreError,
    is_unique_violation,
    load_migrations,
    now,
    placeholders,
    split_tags,
)
from tm.store.filter import (
    DEFAULT_LIMIT,
    MAX_LIMIT,
    SORT_COLUMNS,
    Cursor,
    Filter,
    decode_cursor,
    encode_cursor,
)
from tm.store.hosts import host_from_announce, is_unregistered, normalise_host, registrable_domain
from tm.store.instances import InstanceQueries
from tm.store.torrents import TorrentPage, TorrentQueries
from tm.store.trackers import RiskUpdate, TrackerQueries, UnattributedHost


class Store(TorrentQueries, InstanceQueries, TrackerQueries, AuthQueries):
    """The database handle. See :class:`~tm.store.base.StoreBase`."""


__all__ = [
    "DEFAULT_LIMIT",
    "MAX_LIMIT",
    "SORT_COLUMNS",
    "Cursor",
    "DuplicateError",
    "Filter",
    "Migration",
    "NotFoundError",
    "RiskUpdate",
    "SchemaStatus",
    "Session",
    "Store",
    "StoreBase",
    "StoreError",
    "TorrentPage",
    "UnattributedHost",
    "User",
    "decode_cursor",
    "encode_cursor",
    "host_from_announce",
    "is_unique_violation",
    "is_unregistered",
    "load_migrations",
    "normalise_host",
    "now",
    "placeholders",
    "registrable_domain",
    "split_tags",
]
