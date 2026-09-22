package main

import (
	"os"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
)

// newLogger builds the process logger. Logs go to stderr, always: data
// goes to stdout, so piping `tm torrent list -o json` into jq works with
// any log level set.
func newLogger(cfg config.Log, noColor bool) zerolog.Logger {
	level, err := zerolog.ParseLevel(cfg.Level)
	if err != nil {
		level = zerolog.InfoLevel
	}

	console := cfg.Format == "console"
	if cfg.Format == "auto" {
		console = isTerminal(os.Stderr)
	}

	var logger zerolog.Logger
	if console {
		logger = zerolog.New(zerolog.ConsoleWriter{
			Out:        os.Stderr,
			TimeFormat: "15:04:05",
			NoColor:    noColor,
		})
	} else {
		logger = zerolog.New(os.Stderr)
	}

	logger = logger.Level(level).With().Timestamp().Logger()
	if cfg.IncludeCaller {
		logger = logger.With().Caller().Logger()
	}
	zerolog.TimeFieldFormat = time.RFC3339
	return logger
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func goVersion() string { return runtime.Version() }

// knownSchemaVersion reports the newest migration this binary carries.
func knownSchemaVersion() int {
	return schemaVersionFromMigrations()
}

// buildRevision reads the VCS stamp Go embeds, used when -ldflags were not
// passed (a `go install` build, say).
func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return commit
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return commit
}
