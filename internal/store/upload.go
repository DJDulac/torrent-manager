package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/secret"
)

// ── Per-tracker upload templates ─────────────────────────────────────────

// UploadTemplate reads a tracker's upload rules. A tracker with none
// configured yields a zero template rather than ErrNotFound: the callers
// all want "what are this tracker's rules", and "none set" is an answer.
func (s *Store) UploadTemplate(ctx context.Context, slug string) (model.UploadTemplate, error) {
	out := model.UploadTemplate{TrackerSlug: slug, Enabled: true, SetPrivate: true}

	var (
		id       int64
		announce []byte
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT u.tracker_id, u.enabled, u.title_format, u.description, u.source_flag,
		       u.set_private, u.announce_enc, u.min_description, u.default_category,
		       u.upload_url, u.rules, u.updated_at
		FROM tracker_uploads u
		JOIN trackers k ON k.id = u.tracker_id
		WHERE k.slug = ?`, slug).
		Scan(&id, &out.Enabled, &out.TitleFormat, &out.Description, &out.SourceFlag,
			&out.SetPrivate, &announce, &out.MinDescription, &out.DefaultCategory,
			&out.UploadURL, &out.Rules, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("reading upload template: %w", err)
	}

	if s.box != nil && len(announce) > 0 {
		url, err := s.box.Open(announce, secret.AD("upload", id))
		if err != nil {
			// Same treatment as an undecryptable instance password: the
			// template stays editable, it just cannot be used as-is.
			out.Undecryptable = true
		} else {
			out.AnnounceURL = url
		}
		out.AnnounceSet = true
	}
	return out, nil
}

// UploadTemplates reads every configured template, keyed by tracker slug.
func (s *Store) UploadTemplates(ctx context.Context) (map[string]model.UploadTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT k.slug FROM tracker_uploads u
		JOIN trackers k ON k.id = u.tracker_id`)
	if err != nil {
		return nil, fmt.Errorf("listing upload templates: %w", err)
	}
	defer rows.Close()

	var slugs []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make(map[string]model.UploadTemplate, len(slugs))
	for _, slug := range slugs {
		t, err := s.UploadTemplate(ctx, slug)
		if err != nil {
			return nil, err
		}
		out[slug] = t
	}
	return out, nil
}

// SetUploadTemplate stores a tracker's rules. An empty AnnounceURL keeps
// whatever is stored, so the UI never has to round-trip the passkey.
func (s *Store) SetUploadTemplate(ctx context.Context, t model.UploadTemplate) error {
	if s.box == nil {
		return errors.New("store: no encryption key available")
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM trackers WHERE slug = ?`, t.TrackerSlug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	var announce []byte
	switch {
	case t.AnnounceURL != "":
		sealed, err := s.box.Seal(t.AnnounceURL, secret.AD("upload", id))
		if err != nil {
			return err
		}
		announce = sealed
	default:
		// Keep what is there. A caller that wants it gone clears it with
		// ClearUploadAnnounce, so "leave blank to keep" cannot silently
		// delete a passkey.
		if err := s.db.QueryRowContext(ctx,
			`SELECT announce_enc FROM tracker_uploads WHERE tracker_id = ?`, id).
			Scan(&announce); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO tracker_uploads (tracker_id, enabled, title_format, description,
			source_flag, set_private, announce_enc, min_description, default_category,
			upload_url, rules, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tracker_id) DO UPDATE SET
			enabled=excluded.enabled, title_format=excluded.title_format,
			description=excluded.description, source_flag=excluded.source_flag,
			set_private=excluded.set_private, announce_enc=excluded.announce_enc,
			min_description=excluded.min_description,
			default_category=excluded.default_category,
			upload_url=excluded.upload_url, rules=excluded.rules,
			updated_at=excluded.updated_at`,
		id, t.Enabled, t.TitleFormat, t.Description, t.SourceFlag, t.SetPrivate,
		announce, t.MinDescription, t.DefaultCategory, t.UploadURL, t.Rules, now())
	if err != nil {
		return fmt.Errorf("saving upload template: %w", err)
	}
	s.bumpRevision()
	return nil
}

// ClearUploadAnnounce removes a stored announce URL.
func (s *Store) ClearUploadAnnounce(ctx context.Context, slug string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracker_uploads SET announce_enc = NULL, updated_at = ?
		WHERE tracker_id IN (SELECT id FROM trackers WHERE slug = ?)`, now(), slug)
	if err != nil {
		return fmt.Errorf("clearing upload announce: %w", err)
	}
	s.bumpRevision()
	return nil
}

// ── Remembered description fields ────────────────────────────────────────

// ContentDraft reads what was typed about a release last time. A missing
// draft is an empty one, not an error.
func (s *Store) ContentDraft(ctx context.Context, layoutKey string) (model.ContentDraft, error) {
	out := model.ContentDraft{LayoutKey: layoutKey}
	err := s.db.QueryRowContext(ctx, `
		SELECT title, mediainfo, nfo, screenshots, notes, updated_at
		FROM content_drafts WHERE layout_key = ?`, layoutKey).
		Scan(&out.Title, &out.MediaInfo, &out.NFO, &out.Screenshots, &out.Notes, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("reading content draft: %w", err)
	}
	return out, nil
}

// SaveContentDraft remembers the description fields for a release. An
// empty draft deletes the row rather than storing blanks.
func (s *Store) SaveContentDraft(ctx context.Context, d model.ContentDraft) error {
	if d.Empty() {
		_, err := s.db.ExecContext(ctx,
			`DELETE FROM content_drafts WHERE layout_key = ?`, d.LayoutKey)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO content_drafts (layout_key, title, mediainfo, nfo, screenshots, notes, updated_at)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(layout_key) DO UPDATE SET
			title=excluded.title, mediainfo=excluded.mediainfo, nfo=excluded.nfo,
			screenshots=excluded.screenshots, notes=excluded.notes,
			updated_at=excluded.updated_at`,
		d.LayoutKey, d.Title, d.MediaInfo, d.NFO, d.Screenshots, d.Notes, now())
	if err != nil {
		return fmt.Errorf("saving content draft: %w", err)
	}
	return nil
}

// PruneOrphanDrafts drops drafts whose content is no longer held.
func (s *Store) PruneOrphanDrafts(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM content_drafts WHERE layout_key NOT IN (
			SELECT layout_key FROM torrent_content WHERE layout_key != '')`)
	if err != nil {
		return 0, fmt.Errorf("pruning orphan drafts: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
