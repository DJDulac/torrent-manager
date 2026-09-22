// Command tm runs and operates Torrent Manager.
//
// Subcommands that touch torrents talk to the local database and the
// instances directly, not to a running server over HTTP: they work whether
// or not `tm serve` is running.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/rs/zerolog"
	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/store"
)

// Build metadata, set with -ldflags -X at release time.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Exit codes, as documented in docs/cli.md.
const (
	exitOK          = 0
	exitFailure     = 1
	exitWarnings    = 2
	exitConfig      = 3
	exitAuth        = 4
	exitUnreachable = 5
	exitInterrupted = 130
)

// codedError carries an exit code out of a command action.
type codedError struct {
	code int
	err  error
}

func (e codedError) Error() string { return e.err.Error() }
func (e codedError) Unwrap() error { return e.err }

func fail(code int, format string, args ...any) error {
	return codedError{code: code, err: fmt.Errorf(format, args...)}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := rootCommand().Run(ctx, os.Args); err != nil {
		var coded codedError
		code := exitFailure
		if errors.As(err, &coded) {
			code = coded.code
		}
		if errors.Is(err, context.Canceled) {
			code = exitInterrupted
		}
		// Diagnostics go to stderr so `tm torrent list -o json | jq` works
		// with any log level set.
		fmt.Fprintln(os.Stderr, "tm:", err)
		os.Exit(code)
	}
}

func rootCommand() *cli.Command {
	return &cli.Command{
		Name:                  "tm",
		Usage:                 "view and manage torrents across qBittorrent instances and trackers",
		Version:               version,
		EnableShellCompletion: true,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name: "config", Aliases: []string{"c"},
				Usage:   "path to config.yaml",
				Sources: cli.EnvVars("TM_CONFIG"),
			},
			&cli.StringFlag{
				Name:    "db",
				Usage:   "database path (overrides the config file)",
				Sources: cli.EnvVars("TM_DATABASE_PATH"),
			},
			&cli.StringFlag{
				Name: "log-level", Value: "",
				Usage:   "trace|debug|info|warn|error",
				Sources: cli.EnvVars("TM_LOG_LEVEL"),
			},
			&cli.StringFlag{
				Name: "log-format", Value: "",
				Usage:   "auto|json|console",
				Sources: cli.EnvVars("TM_LOG_FORMAT"),
			},
			&cli.StringFlag{
				Name: "output", Aliases: []string{"o"}, Value: "table",
				Usage: "table|json|csv",
			},
			&cli.BoolFlag{Name: "no-color", Sources: cli.EnvVars("NO_COLOR")},
			&cli.BoolFlag{
				Name: "yes", Aliases: []string{"y"},
				Usage: "skip confirmation prompts",
			},
		},
		Commands: []*cli.Command{
			serveCommand(),
			configCommand(),
			migrateCommand(),
			userCommand(),
			instanceCommand(),
			torrentCommand(),
			trackerCommand(),
			contentCommand(),
			uploadCommand(),
			prowlarrCommand(),
			secretCommand(),
			doctorCommand(),
			demoCommand(),
			versionCommand(),
		},
	}
}

// app is the shared context a command needs: resolved config, a logger and
// (when asked for) an open store.
type app struct {
	cfg   config.Config
	log   zerolog.Logger
	store *store.Store
	cmd   *cli.Command
}

// newApp resolves configuration and builds the logger. It does not open
// the database: some commands do not need one.
func newApp(cmd *cli.Command) (*app, error) {
	cfg, err := config.Load(cmd.String("config"))
	if err != nil {
		return nil, codedError{code: exitConfig, err: err}
	}
	if db := cmd.String("db"); db != "" {
		cfg.Database.Path = db
	}
	if level := cmd.String("log-level"); level != "" {
		cfg.Log.Level = level
	}
	if format := cmd.String("log-format"); format != "" {
		cfg.Log.Format = format
	}
	return &app{cfg: cfg, log: newLogger(cfg.Log, cmd.Bool("no-color")), cmd: cmd}, nil
}

// openStore opens the database and applies migrations.
func (a *app) openStore(ctx context.Context) error {
	box, err := a.secretBox()
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, store.Options{
		Path:        a.cfg.Database.Path,
		BusyTimeout: a.cfg.Database.BusyTimeout,
		Log:         a.log,
		Box:         box,
	})
	if err != nil {
		return err
	}
	a.store = st
	return nil
}

func (a *app) secretBox() (*secret.Box, error) {
	key, source, err := secret.Resolve(
		a.cfg.Security.SecretKey, a.cfg.Security.SecretKeyFile, a.cfg.Database.Path)
	if err != nil {
		return nil, codedError{code: exitConfig, err: err}
	}
	if len(source) > 10 && source[:10] == "generated:" {
		a.log.Warn().Str("key_file", source[10:]).
			Msg("generated a new encryption key; back this file up or set TM_SECURITY_SECRET_KEY")
	}
	return secret.New(key)
}

func (a *app) close() {
	if a.store != nil {
		_ = a.store.Close()
	}
}

// withStore is the common setup for commands that need the database.
func withStore(fn func(ctx context.Context, a *app) error) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		a, err := newApp(cmd)
		if err != nil {
			return err
		}
		defer a.close()
		if err := a.openStore(ctx); err != nil {
			return err
		}
		return fn(ctx, a)
	}
}

func versionCommand() *cli.Command {
	return &cli.Command{
		Name:  "version",
		Usage: "print version, commit and schema information",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			fmt.Printf("tm %s\n", version)
			fmt.Printf("commit:  %s\n", commit)
			fmt.Printf("built:   %s\n", date)
			fmt.Printf("go:      %s\n", goVersion())
			fmt.Printf("schema:  %d\n", knownSchemaVersion())
			return nil
		},
	}
}

// openStoreNoMigrate opens the database without applying migrations, for
// `tm migrate --status` and for doctor's read-only checks.
func (a *app) openStoreNoMigrate(ctx context.Context) error {
	box, err := a.secretBox()
	if err != nil {
		return err
	}
	st, err := store.OpenNoMigrate(ctx, store.Options{
		Path:        a.cfg.Database.Path,
		BusyTimeout: a.cfg.Database.BusyTimeout,
		Log:         a.log,
		Box:         box,
	})
	if err != nil {
		return err
	}
	a.store = st
	return nil
}
