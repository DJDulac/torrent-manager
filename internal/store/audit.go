package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sblah/torrent-manager/internal/model"
)

// WriteAudit records one action. Every destructive write goes through
// here: who, what, which instance, and what the instance said back.
func (s *Store) WriteAudit(ctx context.Context, e model.AuditEntry) error {
	targets, err := json.Marshal(e.Targets)
	if err != nil {
		return err
	}
	if e.At == 0 {
		e.At = now()
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO audit_log (at, actor, action, instance_id, targets, params, outcome, detail, duration_ms)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		e.At, e.Actor, e.Action, e.Instance, string(targets), e.Params, e.Outcome, e.Detail, e.DurationMS)
	if err != nil {
		return fmt.Errorf("writing audit entry: %w", err)
	}
	return nil
}

// Audit reads recent entries, newest first.
func (s *Store) Audit(ctx context.Context, limit int, beforeID int64) ([]model.AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, at, actor, action, instance_id, targets, params, outcome, detail, duration_ms
	      FROM audit_log`
	args := []any{}
	if beforeID > 0 {
		q += ` WHERE id < ?`
		args = append(args, beforeID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("reading audit log: %w", err)
	}
	defer rows.Close()

	var out []model.AuditEntry
	for rows.Next() {
		var e model.AuditEntry
		var targets string
		if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.Action, &e.Instance, &targets,
			&e.Params, &e.Outcome, &e.Detail, &e.DurationMS); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(targets), &e.Targets); err != nil {
			e.Targets = nil
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
