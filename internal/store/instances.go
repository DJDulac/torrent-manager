package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/secret"
)

const instanceCols = `id, name, base_url, username, password_enc, enabled, poll_interval_s,
	allowed_paths, tls_skip_verify, state, last_error, last_ok_at, api_version, app_version`

// scanInstance reads one row and decrypts its password. A credential that
// will not decrypt leaves the instance listed and editable but unpollable,
// rather than failing the whole query.
func (s *Store) scanInstance(sc interface{ Scan(...any) error }) (model.Instance, error) {
	var (
		in       model.Instance
		encPw    []byte
		pollSecs int64
		paths    string
	)
	err := sc.Scan(&in.ID, &in.Name, &in.BaseURL, &in.Username, &encPw, &in.Enabled,
		&pollSecs, &paths, &in.TLSSkipVerify, &in.State, &in.LastError, &in.LastOKAt,
		&in.APIVersion, &in.AppVersion)
	if err != nil {
		return in, err
	}
	in.PollInterval = time.Duration(pollSecs) * time.Second
	if err := json.Unmarshal([]byte(paths), &in.AllowedPaths); err != nil {
		in.AllowedPaths = nil
	}
	if s.box != nil && len(encPw) > 0 {
		pw, err := s.box.Open(encPw, secret.AD("instance", in.ID))
		if err != nil {
			in.Undecryptable = true
		} else {
			in.Password = pw
		}
	}
	return in, nil
}

// ListInstances returns every instance with its live aggregates.
func (s *Store) ListInstances(ctx context.Context) ([]model.Instance, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+instanceCols+` FROM instances ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("listing instances: %w", err)
	}
	defer rows.Close()

	var out []model.Instance
	for rows.Next() {
		in, err := s.scanInstance(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning instance: %w", err)
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.attachInstanceTotals(ctx, out)
}

func (s *Store) attachInstanceTotals(ctx context.Context, list []model.Instance) ([]model.Instance, error) {
	if len(list) == 0 {
		return list, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT instance_id, COUNT(*), COALESCE(SUM(size),0),
		       COALESCE(SUM(up_speed),0), COALESCE(SUM(dl_speed),0)
		FROM torrents GROUP BY instance_id`)
	if err != nil {
		return nil, fmt.Errorf("instance totals: %w", err)
	}
	defer rows.Close()

	totals := map[int64][4]int64{}
	for rows.Next() {
		var id int64
		var t [4]int64
		if err := rows.Scan(&id, &t[0], &t[1], &t[2], &t[3]); err != nil {
			return nil, err
		}
		totals[id] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range list {
		if t, ok := totals[list[i].ID]; ok {
			list[i].Torrents, list[i].SizeBytes = t[0], t[1]
			list[i].UpSpeed, list[i].DlSpeed = t[2], t[3]
		}
	}
	return list, nil
}

// GetInstance looks one up by id.
func (s *Store) GetInstance(ctx context.Context, id int64) (model.Instance, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+instanceCols+` FROM instances WHERE id = ?`, id)
	in, err := s.scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	}
	return in, err
}

// GetInstanceByName looks one up by its unique name, as the CLI does.
func (s *Store) GetInstanceByName(ctx context.Context, name string) (model.Instance, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+instanceCols+` FROM instances WHERE name = ?`, name)
	in, err := s.scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	}
	return in, err
}

// ResolveInstance accepts either a numeric id or a name, which is what
// makes CLI arguments like "seedbox-nl/3f2a..." and "1/3f2a..." both work.
func (s *Store) ResolveInstance(ctx context.Context, ref string) (model.Instance, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return model.Instance{}, ErrNotFound
	}
	if id, err := parseInt(ref); err == nil {
		if in, err := s.GetInstance(ctx, id); err == nil {
			return in, nil
		}
	}
	return s.GetInstanceByName(ctx, ref)
}

// CreateInstance inserts a new instance, encrypting its password. The
// password is sealed in a second step because the associated data binds it
// to the row id, which SQLite only assigns on insert.
func (s *Store) CreateInstance(ctx context.Context, in model.Instance) (model.Instance, error) {
	if s.box == nil {
		return in, errors.New("store: no encryption key available")
	}
	paths, _ := json.Marshal(nonNilPaths(in.AllowedPaths))
	ts := now()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return in, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO instances (name, base_url, username, password_enc, enabled,
			poll_interval_s, allowed_paths, tls_skip_verify, state, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		in.Name, strings.TrimRight(in.BaseURL, "/"), in.Username, []byte{}, in.Enabled,
		int64(in.PollInterval.Seconds()), string(paths), in.TLSSkipVerify,
		model.InstanceUnknown, ts, ts)
	if isUniqueViolation(err) {
		return in, fmt.Errorf("%w: an instance named %q", ErrDuplicate, in.Name)
	}
	if err != nil {
		return in, fmt.Errorf("creating instance: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return in, err
	}
	enc, err := s.box.Seal(in.Password, secret.AD("instance", id))
	if err != nil {
		return in, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET password_enc = ? WHERE id = ?`, enc, id); err != nil {
		return in, err
	}
	if err := tx.Commit(); err != nil {
		return in, err
	}
	in.ID = id
	in.State = model.InstanceUnknown
	return in, nil
}

// UpdateInstance writes the editable fields. An empty password means
// "leave the stored one alone", so the UI never has to round-trip it.
func (s *Store) UpdateInstance(ctx context.Context, in model.Instance) error {
	paths, _ := json.Marshal(nonNilPaths(in.AllowedPaths))
	if in.Password != "" {
		if s.box == nil {
			return errors.New("store: no encryption key available")
		}
		enc, err := s.box.Seal(in.Password, secret.AD("instance", in.ID))
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE instances SET password_enc = ? WHERE id = ?`, enc, in.ID); err != nil {
			return err
		}
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE instances SET name=?, base_url=?, username=?, enabled=?, poll_interval_s=?,
			allowed_paths=?, tls_skip_verify=?, updated_at=? WHERE id=?`,
		in.Name, strings.TrimRight(in.BaseURL, "/"), in.Username, in.Enabled,
		int64(in.PollInterval.Seconds()), string(paths), in.TLSSkipVerify, now(), in.ID)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: an instance named %q", ErrDuplicate, in.Name)
	}
	if err != nil {
		return fmt.Errorf("updating instance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.bumpRevision()
	return nil
}

// SetInstanceStatus records what the poller last observed. It is separate
// from UpdateInstance because the poller owns these columns and the UI
// owns the others.
func (s *Store) SetInstanceStatus(ctx context.Context, id int64, state, lastErr, apiVer, appVer string) error {
	q := `UPDATE instances SET state=?, last_error=?, updated_at=?`
	args := []any{state, lastErr, now()}
	if state == model.InstanceOK {
		q += `, last_ok_at=?`
		args = append(args, now())
	}
	if apiVer != "" {
		q += `, api_version=?`
		args = append(args, apiVer)
	}
	if appVer != "" {
		q += `, app_version=?`
		args = append(args, appVer)
	}
	q += ` WHERE id=? AND (state != ? OR last_error != ?)`
	args = append(args, id, state, lastErr)

	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("setting instance status: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.bumpRevision()
	}
	return nil
}

// DeleteInstance removes an instance. Its mirrored torrents go with it via
// ON DELETE CASCADE; audit history is deliberately kept.
func (s *Store) DeleteInstance(ctx context.Context, id int64, purgeHistory bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if purgeHistory {
		for _, q := range []string{
			`DELETE FROM torrent_samples WHERE instance_id = ?`,
			`DELETE FROM notes WHERE instance_id = ?`,
			`DELETE FROM rollup_hourly WHERE scope = 'instance' AND scope_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM instances WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting instance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpRevision()
	return nil
}

// MarkInstanceStale flags (or clears) every torrent of an unreachable
// instance, so the UI can dim rows instead of hiding them: "I cannot see
// it" and "it is gone" must not look the same.
func (s *Store) MarkInstanceStale(ctx context.Context, id int64, stale bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE torrents SET stale = ? WHERE instance_id = ? AND stale != ?`,
		stale, id, stale)
	if err != nil {
		return fmt.Errorf("marking stale: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.bumpRevision()
	}
	return nil
}

func nonNilPaths(p []string) []string {
	if p == nil {
		return []string{}
	}
	return p
}
