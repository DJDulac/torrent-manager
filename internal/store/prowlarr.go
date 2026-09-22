package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/secret"
)

// ProwlarrConfig is the single Prowlarr server, if one is configured.
type ProwlarrConfig struct {
	BaseURL       string `json:"base_url"`
	APIKey        string `json:"-"`
	Enabled       bool   `json:"enabled"`
	LastSyncAt    int64  `json:"last_sync_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	Undecryptable bool   `json:"undecryptable,omitempty"`
}

// GetProwlarr reads the configuration, or ErrNotFound when Prowlarr has
// never been set up. Prowlarr is optional throughout.
func (s *Store) GetProwlarr(ctx context.Context) (ProwlarrConfig, error) {
	var (
		c   ProwlarrConfig
		enc []byte
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT base_url, api_key_enc, enabled, last_sync_at, last_error FROM prowlarr WHERE id = 1`).
		Scan(&c.BaseURL, &enc, &c.Enabled, &c.LastSyncAt, &c.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if s.box != nil && len(enc) > 0 {
		key, err := s.box.Open(enc, secret.AD("prowlarr", 1))
		if err != nil {
			c.Undecryptable = true
		} else {
			c.APIKey = key
		}
	}
	return c, nil
}

// SetProwlarr stores the configuration. An empty API key keeps the stored
// one, so the UI never has to round-trip the secret.
func (s *Store) SetProwlarr(ctx context.Context, c ProwlarrConfig) error {
	if s.box == nil {
		return errors.New("store: no encryption key available")
	}
	enc := []byte{}
	if c.APIKey != "" {
		sealed, err := s.box.Seal(c.APIKey, secret.AD("prowlarr", 1))
		if err != nil {
			return err
		}
		enc = sealed
	} else {
		existing, err := s.GetProwlarr(ctx)
		if err == nil && existing.APIKey != "" {
			sealed, err := s.box.Seal(existing.APIKey, secret.AD("prowlarr", 1))
			if err != nil {
				return err
			}
			enc = sealed
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO prowlarr (id, base_url, api_key_enc, enabled) VALUES (1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET base_url=excluded.base_url,
			api_key_enc=excluded.api_key_enc, enabled=excluded.enabled`,
		c.BaseURL, enc, c.Enabled)
	if err != nil {
		return fmt.Errorf("saving prowlarr config: %w", err)
	}
	s.bumpRevision()
	return nil
}

// SetProwlarrSyncResult records the outcome of a sync attempt.
func (s *Store) SetProwlarrSyncResult(ctx context.Context, syncErr string) error {
	ts := int64(0)
	if syncErr == "" {
		ts = now()
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE prowlarr SET last_error = ?, last_sync_at = CASE WHEN ? > 0 THEN ? ELSE last_sync_at END
		WHERE id = 1`, syncErr, ts, ts)
	return err
}

// DeleteProwlarr removes the configuration. Trackers keep their policies
// and categories; they are simply no longer Prowlarr-synced.
func (s *Store) DeleteProwlarr(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM prowlarr WHERE id = 1`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE trackers SET prowlarr_synced = 0, prowlarr_id = 0`); err != nil {
		return err
	}
	return tx.Commit()
}

// RotateSecrets re-encrypts every stored credential under a new box, in
// one transaction: a partial rotation would leave some rows unreadable
// under either key.
func (s *Store) RotateSecrets(ctx context.Context, newBox *secret.Box, instances []model.Instance, prowlarr ProwlarrConfig, hasProwlarr bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, in := range instances {
		enc, err := newBox.Seal(in.Password, secret.AD("instance", in.ID))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE instances SET password_enc = ? WHERE id = ?`, enc, in.ID); err != nil {
			return fmt.Errorf("re-encrypting instance %d: %w", in.ID, err)
		}
	}
	if hasProwlarr && prowlarr.APIKey != "" {
		enc, err := newBox.Seal(prowlarr.APIKey, secret.AD("prowlarr", 1))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE prowlarr SET api_key_enc = ? WHERE id = 1`, enc); err != nil {
			return fmt.Errorf("re-encrypting prowlarr key: %w", err)
		}
	}
	return tx.Commit()
}
