"""Prometheus instrumentation.

The metric names are unchanged from the Go build, because
``docs/observability.md`` documents them and someone's dashboards and alerts
are keyed on them. A rename here is a breaking change for the operator even
though nothing in this repository would notice.
"""

from __future__ import annotations

import time

from prometheus_client import Counter, Gauge, Histogram

__all__ = [
    "action_duration",
    "actions",
    "auth_failures",
    "build_info",
    "content_export_duration",
    "content_groups",
    "content_paused",
    "content_pending",
    "content_scanned",
    "content_status",
    "content_sweep",
    "db_size",
    "downloaded_bytes",
    "http_duration",
    "http_requests",
    "instance_api_version",
    "instance_last_success",
    "instance_poll_duration",
    "instance_polls",
    "instance_resyncs",
    "instance_up",
    "maintenance_last_run",
    "maintenance_pruned",
    "prowlarr_search_duration",
    "prowlarr_searches",
    "prowlarr_sync_timestamp",
    "prowlarr_up",
    "set_build_info",
    "sse_clients",
    "sse_dropped",
    "sse_events",
    "stale_torrents",
    "start_time",
    "torrent_bytes",
    "torrents",
    "torrents_by_tracker",
    "transfer_speed",
    "unregistered_torrents",
    "up",
]

# ── Process ──────────────────────────────────────────────────────────────

up = Gauge("tm_up", "1 while the service is running")
start_time = Gauge("tm_start_time_seconds", "Unix time the process started")
build_info = Gauge("tm_build_info", "Build metadata", ["version", "commit", "python"])
db_size = Gauge("tm_db_size_bytes", "SQLite database size in bytes")

# ── HTTP ─────────────────────────────────────────────────────────────────

http_requests = Counter("tm_http_requests_total", "HTTP requests", ["route", "method", "status"])
http_duration = Histogram(
    "tm_http_request_duration_seconds", "HTTP request duration", ["route", "method"]
)
auth_failures = Counter("tm_auth_failures_total", "Rejected login attempts")

# ── Instances and polling ────────────────────────────────────────────────

instance_up = Gauge("tm_instance_up", "1 when an instance last polled cleanly", ["instance"])
instance_polls = Counter("tm_instance_poll_total", "Poll cycles", ["instance", "outcome"])
instance_poll_duration = Histogram(
    "tm_instance_poll_duration_seconds", "Poll cycle duration", ["instance"]
)
instance_resyncs = Counter(
    "tm_instance_poll_full_resync_total", "Full resyncs forced by the instance", ["instance"]
)
instance_last_success = Gauge(
    "tm_instance_last_success_timestamp_seconds", "Last clean poll", ["instance"]
)
instance_api_version = Gauge(
    "tm_instance_api_version_info", "Instance versions", ["instance", "api", "app"]
)

# ── Aggregates ───────────────────────────────────────────────────────────

torrents = Gauge("tm_torrents", "Mirrored torrents", ["instance", "state_group"])
torrent_bytes = Gauge("tm_torrent_bytes", "Mirrored torrent size", ["instance"])
transfer_speed = Gauge("tm_transfer_speed_bytes", "Current transfer rate", ["instance", "way"])
uploaded_bytes = Gauge("tm_uploaded_bytes", "Lifetime uploaded", ["instance"])
downloaded_bytes = Gauge("tm_downloaded_bytes", "Lifetime downloaded", ["instance"])
stale_torrents = Gauge("tm_stale_torrents", "Torrents on an unreachable instance")
unregistered_torrents = Gauge("tm_unregistered_torrents", "Torrents a tracker has dropped")
torrents_by_tracker = Gauge("tm_torrents_by_tracker", "Torrents per tracker", ["tracker", "risk"])

# ── SSE ──────────────────────────────────────────────────────────────────

sse_clients = Gauge("tm_sse_clients", "Connected event-stream clients")
sse_events = Counter("tm_sse_events_total", "Events published", ["event"])
sse_dropped = Counter("tm_sse_dropped_clients_total", "Clients dropped for being too slow")

# ── Actions ──────────────────────────────────────────────────────────────

actions = Counter("tm_action_total", "Write actions", ["action", "outcome"])
action_duration = Histogram("tm_action_duration_seconds", "Write action duration", ["action"])

# ── Prowlarr ─────────────────────────────────────────────────────────────

prowlarr_up = Gauge("tm_prowlarr_up", "1 when Prowlarr last answered")
prowlarr_searches = Counter("tm_prowlarr_search_total", "Searches", ["outcome"])
prowlarr_search_duration = Histogram("tm_prowlarr_search_duration_seconds", "Search duration")
prowlarr_sync_timestamp = Gauge("tm_prowlarr_sync_timestamp_seconds", "Last indexer sync")

# ── Content scan ─────────────────────────────────────────────────────────

content_scanned = Counter("tm_content_scanned_total", "Torrents scanned", ["outcome"])
content_status = Gauge("tm_content_torrents", "Torrents by scan status", ["status"])
content_pending = Gauge("tm_content_scan_pending", "Torrents not yet scanned")
content_paused = Gauge("tm_content_scan_paused", "1 while the scan is paused")
content_sweep = Gauge("tm_content_scan_sweep", "Completed sweeps of the key space")
content_groups = Gauge("tm_content_groups", "Distinct content groups")
content_export_duration = Histogram(
    "tm_content_export_duration_seconds", "torrents/export duration"
)

# ── Maintenance ──────────────────────────────────────────────────────────

maintenance_last_run = Gauge("tm_maintenance_last_run_timestamp_seconds", "Last maintenance pass")
maintenance_pruned = Counter("tm_maintenance_rows_pruned_total", "Rows pruned", ["table"])


def set_build_info(version: str, commit: str, python: str) -> None:
    build_info.labels(version=version, commit=commit, python=python).set(1)


def mark_started() -> None:
    up.set(1)
    start_time.set(time.time())
