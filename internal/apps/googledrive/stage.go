package googledrive

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// stage is one drive_replace call's captured upload: the target file as
// the card showed it and the exact bytes to put there.
type stage struct {
	ID           uuid.UUID
	FileID       string
	FileName     string
	MimeType     string
	ModifiedTime string
	Size         int64
	SHA256       string
	Data         []byte
	CardID       *uuid.UUID
	UploadingTok *uuid.UUID
	UploadingFor bool // an upload started by another approval is still recent
	AppliedToken *uuid.UUID
	Result       string
}

// Caps on bytes waiting for an approval, per workspace: a run that files
// cards nobody answers cannot fill the database.
const (
	maxPendingStages     = 5
	maxPendingStageBytes = 100 << 20
	// stageRetention is how long a finished stage's row (the record, no
	// bytes) is kept.
	stageRetention = "14 days"
	// uploadClaimTTL is how long an upload claim blocks another approval:
	// a crash mid-upload frees the stage after this.
	uploadClaimTTL = "10 minutes"
)

// insertStage stores a new stage, refusing when too much is already waiting.
func insertStage(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, st *stage) error {
	// Count and insert under one per-workspace lock, so two calls at once
	// cannot both pass the cap.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("staging upload: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('drive_stage:' || $1::text))`, tenantID.String()); err != nil {
		return fmt.Errorf("locking stages: %w", err)
	}
	var n int
	var total int64
	if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(sum(size), 0) FROM app_drive_replace_stages
		WHERE tenant_id = $1 AND data IS NOT NULL`, tenantID).Scan(&n, &total); err != nil {
		return fmt.Errorf("counting pending uploads: %w", err)
	}
	if n >= maxPendingStages || total+st.Size > maxPendingStageBytes {
		return fmt.Errorf("%d Drive replacements (%d MB) are already waiting for approval: wait for them to be approved or skipped, then call again",
			n, total>>20)
	}
	err = tx.QueryRow(ctx, `INSERT INTO app_drive_replace_stages
		(tenant_id, file_id, file_name, mime_type, modified_time, size, sha256, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		tenantID, st.FileID, st.FileName, st.MimeType, st.ModifiedTime, st.Size, st.SHA256, st.Data).Scan(&st.ID)
	if err != nil {
		return fmt.Errorf("staging upload: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("staging upload: %w", err)
	}
	return nil
}

// bindStage records which card may approve the stage. Only that card's
// approval uploads it.
func bindStage(ctx context.Context, pool *pgxpool.Pool, tenantID, stageID, cardID uuid.UUID) error {
	tag, err := pool.Exec(ctx, `UPDATE app_drive_replace_stages SET card_id = $3
		WHERE tenant_id = $1 AND id = $2 AND card_id IS NULL`, tenantID, stageID, cardID)
	if err != nil {
		return fmt.Errorf("binding stage to card: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the staged upload is gone or already bound to a card")
	}
	return nil
}

// claimStage is the short transaction before an upload: it finds the stage
// the approved card owns, and either answers from a finished one or marks
// the stage as being uploaded by this approval. The lock is held only for
// this; the upload itself runs outside it. done is true when result is the
// answer of an earlier, finished upload.
func claimStage(ctx context.Context, pool *pgxpool.Pool, tenantID, cardID, token uuid.UUID) (st *stage, done bool, err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("starting upload: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	st = &stage{}
	err = tx.QueryRow(ctx, `SELECT id, file_id, file_name, mime_type, modified_time, size, sha256, data,
			card_id, uploading_token, applied_token, result,
			uploading_at IS NOT NULL AND uploading_at > now() - $3::interval
		FROM app_drive_replace_stages
		WHERE tenant_id = $1 AND card_id = $2 FOR UPDATE`, tenantID, cardID, uploadClaimTTL).
		Scan(&st.ID, &st.FileID, &st.FileName, &st.MimeType, &st.ModifiedTime, &st.Size, &st.SHA256, &st.Data,
			&st.CardID, &st.UploadingTok, &st.AppliedToken, &st.Result, &st.UploadingFor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, errors.New("no staged upload belongs to this approval; ask the agent to call drive_replace again")
	}
	if err != nil {
		return nil, false, fmt.Errorf("loading staged upload: %w", err)
	}
	if st.AppliedToken != nil {
		// Done once, whoever asks: a card that went back to pending while
		// its upload finished late is approved again and gets the same
		// answer, and nothing is uploaded twice.
		return st, true, nil
	}
	if st.Data == nil {
		return nil, false, errors.New("the staged file was cleared when its card was closed: ask the agent to call drive_replace again")
	}
	if st.UploadingFor && (st.UploadingTok == nil || *st.UploadingTok != token) {
		return nil, false, errors.New("another approval of this card is uploading right now: try again in a few minutes")
	}
	if _, err := tx.Exec(ctx, `UPDATE app_drive_replace_stages SET uploading_token = $3, uploading_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, st.ID, token); err != nil {
		return nil, false, fmt.Errorf("claiming staged upload: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("claiming staged upload: %w", err)
	}
	return st, false, nil
}

// releaseStage gives a failed upload's claim back so the card can be retried.
func releaseStage(ctx context.Context, pool *pgxpool.Pool, tenantID, stageID uuid.UUID) {
	_, _ = pool.Exec(context.WithoutCancel(ctx), `UPDATE app_drive_replace_stages SET uploading_token = NULL, uploading_at = NULL
		WHERE tenant_id = $1 AND id = $2 AND applied_token IS NULL`, tenantID, stageID)
}

// finishStage records a finished upload and drops the bytes.
func finishStage(ctx context.Context, pool *pgxpool.Pool, tenantID, stageID, token uuid.UUID, result string) error {
	_, err := pool.Exec(context.WithoutCancel(ctx), `UPDATE app_drive_replace_stages
		SET applied_token = $3, result = $4, data = NULL, uploading_token = NULL, uploading_at = NULL
		WHERE tenant_id = $1 AND id = $2`, tenantID, stageID, token, result)
	if err != nil {
		return fmt.Errorf("recording upload: %w", err)
	}
	return nil
}

// sweepStages drops the bytes of stages whose card is closed (skipped,
// declined, cancelled, expired or deleted) or was never made, and deletes
// old rows. A card still pending or resolving keeps its stage.
func sweepStages(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	if _, err := pool.Exec(ctx, `UPDATE app_drive_replace_stages s SET data = NULL
		WHERE s.tenant_id = $1 AND s.data IS NOT NULL AND (
			(s.card_id IS NULL AND s.created_at < now() - interval '1 hour')
			OR (s.card_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM app_cards c WHERE c.tenant_id = s.tenant_id AND c.id = s.card_id
				AND c.state IN ('pending', 'resolving'))))`, tenantID); err != nil {
		return fmt.Errorf("clearing closed stages: %w", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM app_drive_replace_stages
		WHERE tenant_id = $1 AND data IS NULL AND created_at < now() - $2::interval`, tenantID, stageRetention); err != nil {
		return fmt.Errorf("deleting old stages: %w", err)
	}
	return nil
}
