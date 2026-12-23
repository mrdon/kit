package models

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AllowFetchURL records that a person let Kit open an address for them.
func AllowFetchURL(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, urlHash string) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO fetch_urls (id, tenant_id, user_id, url_hash, allowed_at)
		SELECT $1, $2, $3, $4, now()
		WHERE NOT EXISTS (
			SELECT 1 FROM fetch_urls
			WHERE tenant_id = $2 AND user_id = $3 AND url_hash = $4 AND allowed_at IS NOT NULL)
	`, uuid.New(), tenantID, userID, urlHash)
	if err != nil {
		return fmt.Errorf("allowing fetch url: %w", err)
	}
	return nil
}

// RequestFetchURL records the address an approval card asks about, for the
// person whose run asked. It allows nothing until ApproveFetchURL.
func RequestFetchURL(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, cardID uuid.UUID, urlHash string) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO fetch_urls (id, tenant_id, user_id, url_hash, card_id) VALUES ($1, $2, $3, $4, $5)
	`, uuid.New(), tenantID, userID, urlHash, cardID)
	if err != nil {
		return fmt.Errorf("recording fetch url request: %w", err)
	}
	return nil
}

// ApproveFetchURL allows the address the card asked about, and reports
// whether it is this one.
func ApproveFetchURL(ctx context.Context, pool *pgxpool.Pool, tenantID, cardID uuid.UUID, urlHash string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE fetch_urls SET allowed_at = COALESCE(allowed_at, now())
		WHERE tenant_id = $1 AND card_id = $2 AND url_hash = $3
	`, tenantID, cardID, urlHash)
	if err != nil {
		return false, fmt.Errorf("approving fetch url: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// FetchURLAllowed reports whether the person has typed or approved the address.
func FetchURLAllowed(ctx context.Context, pool *pgxpool.Pool, tenantID, userID uuid.UUID, urlHash string) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM fetch_urls
			WHERE tenant_id = $1 AND user_id = $2 AND url_hash = $3 AND allowed_at IS NOT NULL)
	`, tenantID, userID, urlHash).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("looking up fetch url: %w", err)
	}
	return ok, nil
}

// SessionCalledTool reports whether the model called any of the tools in
// the session, earlier runs included: their results are still in front of it.
func SessionCalledTool(ctx context.Context, pool *pgxpool.Pool, tenantID, sessionID uuid.UUID, names []string) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM session_events e,
				jsonb_array_elements(CASE WHEN jsonb_typeof(e.data->'content') = 'array' THEN e.data->'content' ELSE '[]'::jsonb END) c
			WHERE e.tenant_id = $1 AND e.session_id = $2 AND e.event_type = $3
				AND c->>'type' = 'tool_use' AND c->>'name' = ANY($4))
	`, tenantID, sessionID, string(EventTypeAssistantTurn), names).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("looking for tool calls in session: %w", err)
	}
	return ok, nil
}
