"""A client for the qBittorrent Web API v2, and a pool of them."""

from tm.qbit.client import (
    AddOptions,
    BannedError,
    Client,
    Config,
    ForbiddenError,
    Limits,
    MainData,
    NamedFile,
    QbitError,
    Tracker,
    UnauthorisedError,
    compare_versions,
)
from tm.qbit.hydranos import HydranosClient
from tm.qbit.pool import Pool, config_for
from tm.qbit.view import FIELD_MAP, View, qbit_id

__all__ = [
    "FIELD_MAP",
    "AddOptions",
    "BannedError",
    "Client",
    "Config",
    "ForbiddenError",
    "HydranosClient",
    "Limits",
    "MainData",
    "NamedFile",
    "Pool",
    "QbitError",
    "Tracker",
    "UnauthorisedError",
    "View",
    "compare_versions",
    "config_for",
    "qbit_id",
]
