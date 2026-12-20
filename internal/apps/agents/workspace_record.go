package agents

// The durable record of a run's open workspace (migration 145): which
// sandbox session it is in and which version of each kept file it was
// loaded from. Sync-back decides what changed, and what conflicts, by
// comparing against those versions, so a run that is resumed by another
// Kit process must have them exactly as they were. They are Kit's own
// record: nothing in it comes from the runner. Every statement is scoped
// by tenant.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type workspaceRecord struct {
	SessionID   string
	Base        map[string]baseFile
	OpenedAt    time.Time
	HandedOffAt *time.Time
}

// recordedBase is baseFile on disk.
type recordedBase struct {
	Version *uuid.UUID `json:"v,omitempty"`
	SHA256  string     `json:"s"`
}

// saveRecord writes the workspace's session and base versions. handedOff
// marks it as let go of by a Kit process that was shutting down, for the
// next one to resume. The caller holds w.mu.
func (ws *workspaces) saveRecord(ctx context.Context, w *workspace, handedOff bool) error {
	if w.sess == nil {
		return nil
	}
	base := make(map[string]recordedBase, len(w.base))
	for p, b := range w.base {
		base[p] = recordedBase{Version: b.versionID, SHA256: b.sha256}
	}
	raw, err := json.Marshal(base)
	if err != nil {
		return fmt.Errorf("encoding workspace record: %w", err)
	}
	_, err = ws.pool.Exec(ctx, `
		INSERT INTO app_agent_workspaces (tenant_id, run_id, session_id, base, opened_at, handed_off_at)
		VALUES ($1, $2, $3, $4, $5, CASE WHEN $6 THEN now() END)
		ON CONFLICT (tenant_id, run_id) DO UPDATE SET
			session_id = EXCLUDED.session_id, base = EXCLUDED.base, opened_at = EXCLUDED.opened_at,
			handed_off_at = EXCLUDED.handed_off_at, updated_at = now()`,
		w.run.TenantID, w.run.ID, w.sess.ID(), raw, w.openedAt, handedOff)
	if err != nil {
		return fmt.Errorf("saving workspace record: %w", err)
	}
	return nil
}

// loadRecord returns a run's workspace record, or nil.
func (ws *workspaces) loadRecord(ctx context.Context, tenantID, runID uuid.UUID) (*workspaceRecord, error) {
	var (
		rec workspaceRecord
		raw []byte
	)
	err := ws.pool.QueryRow(ctx, `
		SELECT session_id, base, opened_at, handed_off_at FROM app_agent_workspaces
		WHERE tenant_id = $1 AND run_id = $2`, tenantID, runID).Scan(&rec.SessionID, &raw, &rec.OpenedAt, &rec.HandedOffAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // no record is an answer
	}
	if err != nil {
		return nil, fmt.Errorf("loading workspace record: %w", err)
	}
	var base map[string]recordedBase
	if err := json.Unmarshal(raw, &base); err != nil {
		return nil, fmt.Errorf("decoding workspace record: %w", err)
	}
	rec.Base = make(map[string]baseFile, len(base))
	for p, b := range base {
		rec.Base[p] = baseFile{versionID: b.Version, sha256: b.SHA256}
	}
	return &rec, nil
}

// dropRecord forgets a run's workspace record: its sandbox is closed or
// gone, and there is nothing to come back to.
func (ws *workspaces) dropRecord(ctx context.Context, tenantID, runID uuid.UUID) {
	_, err := ws.pool.Exec(ctx,
		`DELETE FROM app_agent_workspaces WHERE tenant_id = $1 AND run_id = $2`, tenantID, runID)
	if err != nil {
		logErr("dropping workspace record", runID, err)
	}
}

// claimHandOff clears the hand-off mark as a run is resumed, so that it
// is resumed once. It reports whether the mark was there to clear.
func (ws *workspaces) claimHandOff(ctx context.Context, tenantID, runID uuid.UUID) (bool, error) {
	tag, err := ws.pool.Exec(ctx, `
		UPDATE app_agent_workspaces SET handed_off_at = NULL, updated_at = now()
		WHERE tenant_id = $1 AND run_id = $2 AND handed_off_at IS NOT NULL`, tenantID, runID)
	if err != nil {
		return false, fmt.Errorf("claiming handed-off workspace: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
