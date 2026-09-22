package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/api"
	"github.com/sblah/torrent-manager/internal/auth"
	"github.com/sblah/torrent-manager/internal/content"
	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/poller"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/upload"
	"github.com/sblah/torrent-manager/migrations"
)

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:  "serve",
		Usage: "run the HTTP server and the pollers",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "listen", Usage: "override server.listen"},
			&cli.BoolFlag{Name: "no-poll", Usage: "serve cached data without contacting instances"},
			&cli.BoolFlag{Name: "no-metrics", Usage: "disable the metrics endpoint"},
		},
		Action: withStore(runServe),
	}
}

func runServe(ctx context.Context, a *app) error {
	cfg := a.cfg
	if listen := a.cmd.String("listen"); listen != "" {
		cfg.Server.Listen = listen
	}
	if a.cmd.Bool("no-metrics") {
		cfg.Metrics.Enabled = false
	}

	metrics.SetBuildInfo(version, buildRevision(), goVersion())
	metrics.StartTime.Set(float64(time.Now().Unix()))
	metrics.Up.Set(1)
	defer metrics.Up.Set(0)

	if has, err := a.store.HasUser(ctx); err == nil && !has {
		a.log.Warn().Msg("no account configured; run `tm user set-password` before signing in")
	}
	warnIfExposed(a, cfg.Server.Listen, cfg.Server.TLS.Enabled())

	hub := sse.NewHub(sse.Options{Log: a.log})
	metrics.RegisterSSEDropped(func() float64 { return float64(sse.Dropped.Load()) })
	clients := qbit.NewPool()
	pollers := poller.New(a.store, hub, clients, cfg.Poll, a.log)
	risk := poller.NewRiskRunner(a.store, hub, a.log)
	maintenance := poller.NewMaintenance(a.store, cfg.Database, a.log)
	scanner := content.NewScanner(a.store, hub, clients, cfg.Content, cfg.Poll.Timeout, a.log)
	uploads := upload.New(a.store, clients, cfg.Poll.Timeout, version, a.log)
	dispatcher := action.New(a.store, clients, hub, cfg.Actions, cfg.Poll, a.log)
	indexers := indexer.New(a.store, a.log)
	authManager := auth.New(a.store, cfg.Security, cfg.Server.TrustedProxies)

	server := api.New(api.Deps{
		Store:   a.store,
		Actions: dispatcher,
		Indexer: indexers,
		Auth:    authManager,
		Hub:     hub,
		Pollers: pollers,
		Risk:    risk,
		Content: scanner,
		Upload:  uploads,
		Clients: clients,
		Config:  cfg,
		Log:     a.log,
		Version: version,
		Commit:  buildRevision(),
		Started: time.Now(),
	})

	// Background workers. Each owns its own lifecycle and stops with ctx.
	runCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	done := make(chan struct{}, 8)
	start := func(name string, fn func(context.Context)) {
		go func() {
			defer func() { done <- struct{}{} }()
			fn(runCtx)
			a.log.Debug().Str("worker", name).Msg("worker stopped")
		}()
	}
	workers := 0
	if !a.cmd.Bool("no-poll") {
		start("poller", pollers.Run)
		workers++
	} else {
		a.log.Warn().Msg("polling disabled; serving cached data only")
	}
	start("risk", risk.Run)
	start("maintenance", maintenance.Run)
	start("prowlarr-sync", func(c context.Context) { periodicSync(c, a, indexers) })
	start("content-scan", scanner.Run)
	workers += 4

	httpServer := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           server.Handler(),
		ReadHeaderTimeout: cfg.Server.ReadTimeout,
		// No WriteTimeout: it would cut off the SSE stream mid-connection.
		// Request bodies are bounded by MaxBytesReader instead.
		IdleTimeout: 120 * time.Second,
		ErrorLog:    nil,
	}

	var metricsServer *http.Server
	if cfg.Metrics.Enabled && cfg.Metrics.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle(cfg.Metrics.Path, promhttp.Handler())
		metricsServer = &http.Server{Addr: cfg.Metrics.Listen, Handler: mux,
			ReadHeaderTimeout: 10 * time.Second}
		go func() {
			a.log.Info().Str("addr", cfg.Metrics.Listen).Str("path", cfg.Metrics.Path).
				Msg("metrics listener started")
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.log.Error().Err(err).Msg("metrics listener failed")
			}
		}()
	}

	serveErr := make(chan error, 1)
	go func() {
		a.log.Info().
			Str("addr", cfg.Server.Listen).
			Str("base_path", cfg.Server.BasePath).
			Bool("tls", cfg.Server.TLS.Enabled()).
			Str("version", version).
			Msg("server started")
		var err error
		if cfg.Server.TLS.Enabled() {
			err = httpServer.ListenAndServeTLS(cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile)
		} else {
			err = httpServer.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			return fmt.Errorf("listening on %s: %w", cfg.Server.Listen, err)
		}
	case <-ctx.Done():
		a.log.Info().Msg("shutting down")
	}

	// Drain: stop accepting, let in-flight actions finish, then stop the
	// workers and checkpoint the WAL on close.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownGrace)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		a.log.Warn().Err(err).Msg("graceful shutdown timed out")
	}
	if metricsServer != nil {
		_ = metricsServer.Shutdown(shutdownCtx)
	}

	cancelWorkers()
	for range workers {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			a.log.Warn().Msg("worker did not stop in time")
		}
	}
	a.log.Info().Msg("stopped")
	return nil
}

// periodicSync refreshes Prowlarr indexers every 12 hours. A failure is
// recorded and surfaced in Settings, never fatal.
func periodicSync(ctx context.Context, a *app, indexers *indexer.Service) {
	ticker := time.NewTicker(12 * time.Hour)
	defer ticker.Stop()

	first := time.NewTimer(45 * time.Second)
	defer first.Stop()

	run := func() {
		if _, err := indexers.Sync(ctx); err != nil {
			if !errors.Is(err, indexer.ErrNotConfigured) {
				a.log.Warn().Err(err).Msg("prowlarr sync failed")
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			run()
		case <-ticker.C:
			run()
		}
	}
}

// warnIfExposed says something once, loudly, when the service binds a
// non-loopback address without TLS. One authenticated request here can
// delete terabytes.
func warnIfExposed(a *app, listen string, tls bool) {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return
	}
	if host == "" || host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return
	}
	if tls {
		return
	}
	a.log.Warn().Str("listen", listen).
		Msg("listening on a non-loopback address without TLS; put this behind a TLS-terminating proxy")
	if !a.cfg.Security.CookieSecure {
		a.log.Warn().Msg("security.cookie_secure is false; session cookies will travel in the clear")
	}
}

// schemaVersionFromMigrations reports the newest migration in the binary.
func schemaVersionFromMigrations() int {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return 0
	}
	best := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(prefix); err == nil && n > best {
			best = n
		}
	}
	return best
}
