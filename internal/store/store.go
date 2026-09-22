// Package store owns the SQLite database. It is the only package in the
// project that contains SQL: handlers never see a *sql.DB.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"

	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/migrations"
)

// ErrNotFound is returned by every single-row lookup that misses.
var ErrNotFound = errors.New("not found")

// ErrDuplicate is returned when a uniquely-named row already exists, so
// callers can report "that name is taken" rather than a raw SQLite
// constraint message.
var ErrDuplicate = errors.New("already exists")

// isUniqueViolation reports whether an error is a UNIQUE constraint
// failure. The driver does not expose a typed error for this, so the
// message is matched — narrowly, and only to improve the wording.
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Store is the database handle plus the monotonic revision counter that
// SSE clients use to detect a missed window.
type Store struct {
	db  *sql.DB
	log zerolog.Logger
	box *secret.Box

	// revision is seeded from the wall clock so it keeps increasing across
	// restarts; a client reconnecting with an old id gets a resync rather
	// than a silently incomplete stream.
	revision atomic.Int64
}

// Options configures Open.
type Options struct {
	Path        string
	BusyTimeout time.Duration
	Log         zerolog.Logger

	// Box encrypts stored credentials. Nil is allowed for read-only uses
	// that never touch a password column (migrate, doctor's schema check).
	Box *secret.Box
}

// Open opens (creating if needed) the database and applies pending
// migrations.
func Open(ctx context.Context, opt Options) (*Store, error) {
	s, err := OpenNoMigrate(ctx, opt)
	if err != nil {
		return nil, err
	}
	if err := s.Migrate(ctx); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// OpenNoMigrate opens the database without applying migrations, for
// `tm migrate --status` and read-only inspection.
func OpenNoMigrate(ctx context.Context, opt Options) (*Store, error) {
	if dir := filepath.Dir(opt.Path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	busy := opt.BusyTimeout
	if busy <= 0 {
		busy = 5 * time.Second
	}

	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)"+
		"&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=auto_vacuum(INCREMENTAL)",
		opt.Path, busy.Milliseconds())

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	// SQLite tolerates one writer. Readers are cheap under WAL, but the
	// driver serialises per connection, so a small pool plus the busy
	// timeout is the right shape here.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(0)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening database %s: %w", opt.Path, err)
	}

	s := &Store{db: db, box: opt.Box, log: opt.Log.With().Str("component", "store").Logger()}
	s.revision.Store(time.Now().UnixMilli())
	return s, nil
}

// Close releases the database, checkpointing the WAL on the way out.
func (s *Store) Close() error {
	_, _ = s.db.ExecContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

// DB exposes the handle for the rare caller that needs it (tests, doctor).
func (s *Store) DB() *sql.DB { return s.db }

// Revision returns the current store revision.
func (s *Store) Revision() int64 { return s.revision.Load() }

// bumpRevision advances the counter and returns the new value.
func (s *Store) bumpRevision() int64 { return s.revision.Add(1) }

// ── Migrations ───────────────────────────────────────────────────────────

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("reading migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		numStr, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			return nil, fmt.Errorf("migration %s: expected NNNN_name.sql", e.Name())
		}
		n, err := strconv.Atoi(numStr)
		if err != nil {
			return nil, fmt.Errorf("migration %s: bad version prefix: %w", e.Name(), err)
		}
		body, err := migrations.FS.ReadFile(e.Name())
		if err != nil {
			return nil, fmt.Errorf("reading migration %s: %w", e.Name(), err)
		}
		out = append(out, migration{version: n, name: e.Name(), sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// SchemaStatus reports the applied and available schema versions.
func (s *Store) SchemaStatus(ctx context.Context) (applied, available int, pending []string, err error) {
	all, err := loadMigrations()
	if err != nil {
		return 0, 0, nil, err
	}
	if len(all) > 0 {
		available = all[len(all)-1].version
	}
	applied, err = s.schemaVersion(ctx)
	if err != nil {
		return 0, available, nil, err
	}
	for _, m := range all {
		if m.version > applied {
			pending = append(pending, m.name)
		}
	}
	return applied, available, pending, nil
}

func (s *Store) schemaVersion(ctx context.Context) (int, error) {
	if _, err := s.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return 0, fmt.Errorf("creating schema_version: %w", err)
	}
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("reading schema version: %w", err)
	}
	return int(v.Int64), nil
}

// Migrate applies every migration newer than the recorded version, each in
// its own transaction. It refuses to run against a database created by a
// newer binary: proceeding would corrupt data.
func (s *Store) Migrate(ctx context.Context) error {
	all, err := loadMigrations()
	if err != nil {
		return err
	}
	current, err := s.schemaVersion(ctx)
	if err != nil {
		return err
	}
	var available int
	if len(all) > 0 {
		available = all[len(all)-1].version
	}
	if current > available {
		return fmt.Errorf("database schema is version %d but this binary only knows %d: "+
			"downgrade not supported, restore from backup", current, available)
	}

	for _, m := range all {
		if m.version <= current {
			continue
		}
		s.log.Info().Int("version", m.version).Str("migration", m.name).Msg("applying migration")
		if err := s.applyMigration(ctx, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

func (s *Store) applyMigration(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (?)`, m.version); err != nil {
		return err
	}
	return tx.Commit()
}

// ── Small helpers shared by the query files ──────────────────────────────

func now() int64 { return time.Now().Unix() }

// splitTags turns qBittorrent's comma-separated tag string into a slice.
func splitTags(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// placeholders renders "?,?,?" for an IN clause of n values.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// Size returns the database file size in bytes, for metrics and doctor.
func (s *Store) Size(ctx context.Context) (int64, error) {
	var pageCount, pageSize int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, err
	}
	return pageCount * pageSize, nil
}

func parseInt(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

// PendingSQL returns the statements `tm migrate` would run, for --dry-run.
func (s *Store) PendingSQL(ctx context.Context) (string, error) {
	all, err := loadMigrations()
	if err != nil {
		return "", err
	}
	current, err := s.schemaVersion(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, m := range all {
		if m.version <= current {
			continue
		}
		fmt.Fprintf(&b, "-- %s\n%s\n", m.name, strings.TrimSpace(m.sql))
		fmt.Fprintf(&b, "INSERT INTO schema_version (version) VALUES (%d);\n\n", m.version)
	}
	return b.String(), nil
}
