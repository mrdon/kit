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
	AppliedToken *uuid.UUID
	Result       string
}

// stageRetention is how long a stage outlives its card; a card that is
// never approved expires in a week.
const stageRetention = "14 days"

func insertStage(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, st *stage) error {
	// Old stages of this workspace go first: a skipped card leaves one behind.
	if _, err := pool.Exec(ctx, `DELETE FROM app_drive_replace_stages
		WHERE tenant_id = $1 AND created_at < now() - $2::interval`, tenantID, stageRetention); err != nil {
		return fmt.Errorf("clearing old stages: %w", err)
	}
	err := pool.QueryRow(ctx, `INSERT INTO app_drive_replace_stages
		(tenant_id, file_id, file_name, mime_type, modified_time, size, sha256, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		tenantID, st.FileID, st.FileName, st.MimeType, st.ModifiedTime, st.Size, st.SHA256, st.Data).Scan(&st.ID)
	if err != nil {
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

// lockStage loads the stage the approved card owns (one per card), locked until tx ends.
func lockStage(ctx context.Context, tx pgx.Tx, tenantID, cardID uuid.UUID) (*stage, error) {
	var st stage
	err := tx.QueryRow(ctx, `SELECT id, file_id, file_name, mime_type, modified_time, size, sha256, data,
			card_id, applied_token, result
		FROM app_drive_replace_stages
		WHERE tenant_id = $1 AND card_id = $2 FOR UPDATE`, tenantID, cardID).
		Scan(&st.ID, &st.FileID, &st.FileName, &st.MimeType, &st.ModifiedTime, &st.Size, &st.SHA256, &st.Data,
			&st.CardID, &st.AppliedToken, &st.Result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("no staged upload belongs to this approval; ask the agent to call drive_replace again")
	}
	if err != nil {
		return nil, fmt.Errorf("loading staged upload: %w", err)
	}
	return &st, nil
}

func markApplied(ctx context.Context, tx pgx.Tx, tenantID, stageID, token uuid.UUID, result string) error {
	_, err := tx.Exec(ctx, `UPDATE app_drive_replace_stages SET applied_token = $3, result = $4, data = NULL
		WHERE tenant_id = $1 AND id = $2`, tenantID, stageID, token, result)
	if err != nil {
		return fmt.Errorf("recording upload: %w", err)
	}
	return nil
}
