package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// User is the single built-in account.
type User struct {
	Username     string
	PasswordHash string
	UpdatedAt    int64
}

// GetUser reads the account, or ErrNotFound when none is set up yet.
func (s *Store) GetUser(ctx context.Context) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx,
		`SELECT username, password_hash, updated_at FROM app_user WHERE id = 1`).
		Scan(&u.Username, &u.PasswordHash, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// SetUser creates or replaces the account.
func (s *Store) SetUser(ctx context.Context, username, hash string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO app_user (id, username, password_hash, updated_at) VALUES (1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET username=excluded.username,
			password_hash=excluded.password_hash, updated_at=excluded.updated_at`,
		username, hash, now())
	if err != nil {
		return fmt.Errorf("saving user: %w", err)
	}
	return nil
}

// HasUser reports whether an account exists, so the UI can show a setup
// prompt rather than a login form that nothing can satisfy.
func (s *Store) HasUser(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_user`).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// CreateSession stores a hashed session token. Only the hash is kept: a
// database leak must not hand out live sessions.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, ttl time.Duration, userAgent, ip string) error {
	ts := now()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (token_hash, created_at, last_used, expires_at, user_agent, ip)
		VALUES (?,?,?,?,?,?)`,
		tokenHash, ts, ts, ts+int64(ttl.Seconds()), userAgent, ip)
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}
	return nil
}

// Session is a live login.
type Session struct {
	CreatedAt int64
	LastUsed  int64
	ExpiresAt int64
}

// TouchSession validates a token and refreshes its idle timer. An expired
// or idle-expired session is deleted and reported as not found.
func (s *Store) TouchSession(ctx context.Context, tokenHash []byte, idleTTL time.Duration) (Session, error) {
	var sess Session
	err := s.db.QueryRowContext(ctx,
		`SELECT created_at, last_used, expires_at FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&sess.CreatedAt, &sess.LastUsed, &sess.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, ErrNotFound
	}
	if err != nil {
		return sess, err
	}

	ts := now()
	idleCutoff := int64(0)
	if idleTTL > 0 {
		idleCutoff = ts - int64(idleTTL.Seconds())
	}
	if sess.ExpiresAt < ts || sess.LastUsed < idleCutoff {
		_ = s.DeleteSession(ctx, tokenHash)
		return sess, ErrNotFound
	}
	// Only write once a minute: every authenticated request would
	// otherwise contend for the writer.
	if ts-sess.LastUsed > 60 {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE sessions SET last_used = ? WHERE token_hash = ?`, ts, tokenHash); err != nil {
			return sess, err
		}
	}
	return sess, nil
}

// DeleteSession ends one session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteAllSessions ends every session, as a password change does.
func (s *Store) DeleteAllSessions(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountSessions reports how many live sessions exist.
func (s *Store) CountSessions(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE expires_at > ?`, now()).Scan(&n)
	return n, err
}
