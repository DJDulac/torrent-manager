"""The audit log: every destructive write, and what the instance said back."""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any

from tm.models import AuditEntry, TorrentRef
from tm.store.base import StoreBase, now

__all__ = ["AuditQueries", "AuditSummary"]

MAX_AUDIT_LIMIT = 500
DEFAULT_AUDIT_LIMIT = 100


@dataclass(slots=True)
class AuditSummary:
    """Counts of recent actions — the dashboard's "what has this been
    doing" panel."""

    since: int = 0
    total: int = 0
    by_outcome: dict[str, int] = field(default_factory=dict)
    by_action: dict[str, int] = field(default_factory=dict)

    def as_json(self) -> dict[str, Any]:
        return {
            "since": self.since,
            "total": self.total,
            "by_outcome": self.by_outcome,
            "by_action": self.by_action,
        }


class AuditQueries(StoreBase):
    """Mixed into :class:`tm.store.Store`."""

    async def write_audit(self, entry: AuditEntry) -> None:
        """Record one action: who, what, which instance, what came back."""
        await self.execute(
            """INSERT INTO audit_log
                   (at, actor, action, instance_id, targets, params, outcome, detail, duration_ms)
               VALUES (?,?,?,?,?,?,?,?,?)""",
            (
                entry.at or now(),
                entry.actor,
                entry.action,
                entry.instance,
                json.dumps([t.model_dump() for t in entry.targets]),
                entry.params,
                entry.outcome,
                entry.detail,
                entry.duration_ms,
            ),
        )

    async def audit(self, limit: int = 0, before_id: int = 0) -> list[AuditEntry]:
        """Recent entries, newest first."""
        if limit <= 0 or limit > MAX_AUDIT_LIMIT:
            limit = DEFAULT_AUDIT_LIMIT
        sql = """SELECT id, at, actor, action, instance_id, targets, params,
                        outcome, detail, duration_ms
                 FROM audit_log"""
        args: list[Any] = []
        if before_id > 0:
            sql += " WHERE id < ?"
            args.append(before_id)
        sql += " ORDER BY id DESC LIMIT ?"
        args.append(limit)

        out = []
        for row in await self.fetch_all(sql, args):
            try:
                targets = [TorrentRef(**t) for t in json.loads(row[5] or "[]")]
            except (ValueError, TypeError):
                # A malformed targets blob must not hide the rest of the
                # entry: the action and its outcome are the point.
                targets = []
            out.append(
                AuditEntry(
                    id=row[0],
                    at=row[1],
                    actor=row[2],
                    action=row[3],
                    instance=row[4] or 0,
                    targets=targets,
                    params=row[6] or "",
                    outcome=row[7],
                    detail=row[8] or "",
                    duration_ms=row[9],
                )
            )
        return out

    async def audit_summary(self, since: int) -> AuditSummary:
        summary = AuditSummary(since=since)
        for action, outcome, count in await self.fetch_all(
            "SELECT action, outcome, COUNT(*) FROM audit_log WHERE at >= ? GROUP BY action, outcome",
            (since,),
        ):
            summary.total += count
            summary.by_outcome[outcome] = summary.by_outcome.get(outcome, 0) + count
            summary.by_action[action] = summary.by_action.get(action, 0) + count
        return summary
