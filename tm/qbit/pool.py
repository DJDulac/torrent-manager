"""One client per instance, so a poll cycle and an action do not each pay
for a fresh login.

A client is rebuilt when its connection details change, which is how an edit
in the UI takes effect immediately rather than at the next restart.
"""

from __future__ import annotations

import asyncio
from collections.abc import Iterable
from contextlib import suppress

import httpx

from tm.models import KIND_HYDRANOS, Instance
from tm.qbit.client import Client, Config
from tm.qbit.hydranos import HydranosClient

__all__ = ["Pool", "config_for"]


def config_for(instance: Instance, timeout: float) -> Config:
    """How to reach an instance, its kind included."""
    return Config(
        base_url=instance.base_url,
        username=instance.username,
        password=instance.password,
        tls_skip_verify=instance.tls_skip_verify,
        timeout=timeout,
        kind=instance.kind,
    )


class Pool:
    """Caches clients by instance id."""

    def __init__(self, *, transport: httpx.AsyncBaseTransport | None = None) -> None:
        self._clients: dict[int, tuple[Config, Client]] = {}
        self._lock = asyncio.Lock()
        # Tests inject a transport that emulates qBittorrent, so the whole
        # write path can be exercised without a socket. Nothing else passes
        # this.
        self._transport = transport

    async def get(self, instance_id: int, cfg: Config) -> Client:
        """Return the client for an instance, building or rebuilding as needed."""
        async with self._lock:
            existing = self._clients.get(instance_id)
            if existing is not None and existing[0] == cfg:
                return existing[1]
            kind = HydranosClient if cfg.kind == KIND_HYDRANOS else Client
            client = kind(cfg, transport=self._transport)
            if existing is not None:
                # The old client owns a connection pool and a cookie jar;
                # dropping the reference without closing it leaks both.
                await self._aclose(existing[1])
            self._clients[instance_id] = (cfg, client)
            return client

    async def drop(self, instance_id: int) -> None:
        """Discard an instance's client, e.g. after it is deleted."""
        async with self._lock:
            existing = self._clients.pop(instance_id, None)
        if existing is not None:
            await self._aclose(existing[1])

    async def retain(self, keep: Iterable[int]) -> None:
        """Drop every client whose instance is not in *keep*."""
        keeping = set(keep)
        async with self._lock:
            gone = [i for i in self._clients if i not in keeping]
            dropped = [self._clients.pop(i)[1] for i in gone]
        for client in dropped:
            await self._aclose(client)

    async def aclose(self) -> None:
        """Close every client. Called on shutdown."""
        async with self._lock:
            clients = [client for _, client in self._clients.values()]
            self._clients.clear()
        for client in clients:
            await self._aclose(client)

    @staticmethod
    async def _aclose(client: Client) -> None:
        with suppress(Exception):
            await client.aclose()
