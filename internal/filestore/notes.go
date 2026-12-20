package filestore

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

// MaxNoteRunes is how long a file's note may be.
const MaxNoteRunes = 200

// CleanNote makes a note what a note is: one short line. Notes are shown
// in listings and put, as data, into the prompt of every agent run that
// can see the file, so a note cannot carry line breaks, control
// characters or a page of text. Everything that sets a note goes through
// here.
func CleanNote(note string) string {
	var b strings.Builder
	space := false
	n := 0
	for _, r := range note {
		switch {
		case unicode.IsSpace(r), r == '\u2028', r == '\u2029':
			space = b.Len() > 0
			continue
		case unicode.IsControl(r), !unicode.IsPrint(r), unicode.Is(unicode.Cf, r):
			continue // control, invisible and formatting characters
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
		}
		if n >= MaxNoteRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// SetNote replaces a live file's note and records who set it.
func (s *Store) SetNote(ctx context.Context, tenantID, fileID uuid.UUID, note string, by *uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE files SET note = $3, note_by = $4, note_at = now(), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL`, tenantID, fileID, CleanNote(note), by)
	if err != nil {
		return fmt.Errorf("setting file note: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrFileNotFound
	}
	return nil
}

// RunSavedFile reports whether a run saved a version of a file.
func (s *Store) RunSavedFile(ctx context.Context, tenantID, fileID, runID uuid.UUID) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM file_versions
		               WHERE tenant_id = $1 AND file_id = $2 AND run_id = $3)`, tenantID, fileID, runID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking what the run saved: %w", err)
	}
	return ok, nil
}

// NoteNewFiles gives note to every live file that this run created (all
// its versions are the run's) and that still has no note, and returns
// them.
func (s *Store) NoteNewFiles(ctx context.Context, tenantID, runID uuid.UUID, note string, by *uuid.UUID) ([]File, error) {
	note = CleanNote(note)
	rows, err := s.pool.Query(ctx, `
		WITH noted AS (
			UPDATE files f SET note = $3, note_by = $4, note_at = now(), updated_at = now()
			WHERE f.tenant_id = $1 AND f.deleted_at IS NULL AND f.note = ''
			  AND EXISTS (SELECT 1 FROM file_versions v
			              WHERE v.tenant_id = f.tenant_id AND v.file_id = f.id AND v.run_id = $2)
			  AND NOT EXISTS (SELECT 1 FROM file_versions v
			              WHERE v.tenant_id = f.tenant_id AND v.file_id = f.id AND v.run_id IS DISTINCT FROM $2)
			RETURNING f.id)
		SELECT `+fileColumns+fileFrom+`
		WHERE f.tenant_id = $1 AND f.id IN (SELECT id FROM noted)
		ORDER BY f.scope_kind, f.path`, tenantID, runID, note, by)
	if err != nil {
		return nil, fmt.Errorf("noting new kept files: %w", err)
	}
	out, err := scanFiles(rows)
	for i := range out {
		// The SELECT sees the snapshot from before the UPDATE.
		out[i].Note = note
	}
	return out, err
}
