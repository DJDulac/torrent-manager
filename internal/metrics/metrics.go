// Package metrics declares the Prometheus collectors. Instance labels use
// the instance name, not its id, so a dashboard survives a database
// rebuild. Nothing is labelled by infohash or torrent name: that is
// unbounded cardinality and the fastest way to make Prometheus fall over.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	BuildInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_build_info",
		Help: "Build metadata, always 1.",
	}, []string{"version", "commit", "go_version"})

	Up = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_up",
		Help: "1 while the process is serving.",
	})

	StartTime = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_start_time_seconds",
		Help: "Unix start time of the process.",
	})

	// ── Instances and polling ────────────────────────────────────────────

	InstanceUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_instance_up",
		Help: "1 when the instance last polled successfully. The alert that matters.",
	}, []string{"instance"})

	PollDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tm_instance_poll_duration_seconds",
		Help:    "Time for one poll cycle against an instance.",
		Buckets: prometheus.DefBuckets,
	}, []string{"instance"})

	PollTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_instance_poll_total",
		Help: "Poll attempts by outcome.",
	}, []string{"instance", "result"})

	PollFullResync = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_instance_poll_full_resync_total",
		Help: "Full resyncs. Climbing means the request id keeps resetting.",
	}, []string{"instance"})

	InstanceLastSuccess = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_instance_last_success_timestamp_seconds",
		Help: "Unix time of the instance's last successful poll.",
	}, []string{"instance"})

	InstanceVersion = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_instance_api_version_info",
		Help: "Probed instance versions, always 1.",
	}, []string{"instance", "api_version", "app_version"})

	// ── Torrents ─────────────────────────────────────────────────────────

	Torrents = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_torrents",
		Help: "Torrents per instance and coarse state group.",
	}, []string{"instance", "state_group"})

	TorrentsByTracker = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_torrents_by_tracker",
		Help: "Torrents per tracker and risk state.",
	}, []string{"tracker", "risk"})

	TorrentBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_torrent_bytes",
		Help: "Total torrent size per instance.",
	}, []string{"instance"})

	Uploaded = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_uploaded_bytes",
		Help: "Bytes uploaded as reported by the instance.",
	}, []string{"instance"})

	Downloaded = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_downloaded_bytes",
		Help: "Bytes downloaded as reported by the instance.",
	}, []string{"instance"})

	Speed = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_transfer_speed_bytes",
		Help: "Current transfer speed per instance and direction.",
	}, []string{"instance", "direction"})

	Unregistered = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_unregistered_torrents",
		Help: "Torrents whose tracker says they are gone.",
	}, []string{"instance"})

	StaleTorrents = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_stale_torrents",
		Help: "Torrents on an unreachable instance.",
	}, []string{"instance"})

	// ── Actions and API ──────────────────────────────────────────────────

	ActionTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_action_total",
		Help: "Write actions by outcome.",
	}, []string{"action", "result"})

	ActionDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tm_action_duration_seconds",
		Help:    "Time to dispatch a write action.",
		Buckets: prometheus.DefBuckets,
	}, []string{"action"})

	HTTPRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_http_requests_total",
		Help: "HTTP requests by route pattern, method and status.",
	}, []string{"route", "method", "status"})

	HTTPDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tm_http_request_duration_seconds",
		Help:    "HTTP request duration by route pattern.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route", "method"})

	SSEClients = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_sse_clients",
		Help: "Connected server-sent-event clients.",
	})

	SSEEvents = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_sse_events_total",
		Help: "Events published by name.",
	}, []string{"event"})

	// A CounterFunc, because the count lives in package sse, which stays
	// free of a Prometheus dependency.
	sseDroppedSource func() float64 = func() float64 { return 0 }

	AuthFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "tm_auth_failures_total",
		Help: "Failed login attempts.",
	})

	// ── Prowlarr and storage ─────────────────────────────────────────────

	ProwlarrUp = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_prowlarr_up",
		Help: "1 when Prowlarr last responded.",
	})

	ProwlarrSync = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_prowlarr_sync_timestamp_seconds",
		Help: "Unix time of the last successful indexer sync.",
	})

	ProwlarrSearchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "tm_prowlarr_search_duration_seconds",
		Help:    "Search latency through Prowlarr.",
		Buckets: prometheus.DefBuckets,
	})

	ProwlarrSearch = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_prowlarr_search_total",
		Help: "Searches by outcome.",
	}, []string{"result"})

	DBSize = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_db_size_bytes",
		Help: "SQLite database size.",
	})

	MaintenanceRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_maintenance_last_run_timestamp_seconds",
		Help: "Unix time of the last maintenance pass.",
	})

	MaintenancePruned = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_maintenance_rows_pruned_total",
		Help: "Rows removed by retention, per table.",
	}, []string{"table"})
)

// RegisterSSEDropped wires the hub's drop counter into the registry. It
// is a CounterFunc so package sse keeps no Prometheus dependency.
func RegisterSSEDropped(fn func() float64) {
	sseDroppedSource = fn
	promauto.NewCounterFunc(prometheus.CounterOpts{
		Name: "tm_sse_dropped_clients_total",
		Help: "Clients disconnected for reading too slowly.",
	}, func() float64 { return sseDroppedSource() })
}

// SetBuildInfo records build metadata once at startup.
func SetBuildInfo(version, commit, goVersion string) {
	BuildInfo.WithLabelValues(version, commit, goVersion).Set(1)
}

// ForgetInstance drops an instance's series after it is deleted, so a
// removed seedbox does not linger as a flat line forever.
func ForgetInstance(name string) {
	InstanceUp.DeleteLabelValues(name)
	InstanceLastSuccess.DeleteLabelValues(name)
	TorrentBytes.DeleteLabelValues(name)
	Uploaded.DeleteLabelValues(name)
	Downloaded.DeleteLabelValues(name)
	Unregistered.DeleteLabelValues(name)
	StaleTorrents.DeleteLabelValues(name)
	Torrents.DeletePartialMatch(prometheus.Labels{"instance": name})
	Speed.DeletePartialMatch(prometheus.Labels{"instance": name})
	PollDuration.DeletePartialMatch(prometheus.Labels{"instance": name})
	PollTotal.DeletePartialMatch(prometheus.Labels{"instance": name})
	InstanceVersion.DeletePartialMatch(prometheus.Labels{"instance": name})
}

// ── Content identity ─────────────────────────────────────────────────────

var (
	ContentScanned = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tm_content_scanned_total",
		Help: "Torrents whose content identity was computed, by outcome.",
	}, []string{"result"})

	ContentStatus = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tm_content_torrents",
		Help: "Distinct infohashes by identity status.",
	}, []string{"status"})

	ContentPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_content_scan_pending",
		Help: "Infohashes still waiting to be scanned.",
	})

	ContentPaused = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_content_scan_paused",
		Help: "1 while the content scan is paused.",
	})

	ContentSweep = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_content_scan_sweep",
		Help: "Completed passes over the infohash key space.",
	})

	ContentGroups = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "tm_content_groups",
		Help: "Content groups holding more than one torrent.",
	})

	ContentExportDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "tm_content_export_duration_seconds",
		Help:    "Time to export one .torrent from an instance.",
		Buckets: prometheus.DefBuckets,
	})
)
