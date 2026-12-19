package models

// Narrow, tenant-filtered edits to an integration's non-secret config.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MarkTenantIntegrationConfigOnce merges patch into the non-secret config
// of a tenant-scoped integration, but only if config has no onceKey yet.
// It reports whether this call was the one that wrote it, so a caller can
// do something exactly once across processes (e.g. tell the admins a key
// was rejected) without a table of its own.
func MarkTenantIntegrationConfigOnce(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantID uuid.UUID,
	provider, authType, onceKey string,
	patch map[string]any,
) (bool, error) {
	patchJSON, err := json.Marshal(patch)
	if err != nil {
		return false, fmt.Errorf("marshaling config patch: %w", err)
	}
	ct, err := pool.Exec(ctx, `
		UPDATE integrations
		SET config = COALESCE(config, '{}'::jsonb) || $4::jsonb
		WHERE tenant_id = $1 AND provider = $2 AND auth_type = $3
		  AND user_id IS NULL
		  AND NOT (COALESCE(config, '{}'::jsonb) ? $5)`,
		tenantID, provider, authType, patchJSON, onceKey,
	)
	if err != nil {
		return false, fmt.Errorf("marking integration config: %w", err)
	}
	return ct.RowsAffected() == 1, nil
}

// RemoveTenantIntegrationConfigKeys deletes keys from the non-secret
// config of a tenant-scoped integration, but only while config[matchKey]
// still equals matchValue, so a mark left on one stored secret is never
// cleared for its replacement. It reports whether a row changed.
func RemoveTenantIntegrationConfigKeys(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantID uuid.UUID,
	provider, authType, matchKey, matchValue string,
	keys []string,
) (bool, error) {
	ct, err := pool.Exec(ctx, `
		UPDATE integrations
		SET config = COALESCE(config, '{}'::jsonb) - $6::text[]
		WHERE tenant_id = $1 AND provider = $2 AND auth_type = $3
		  AND user_id IS NULL
		  AND COALESCE(config, '{}'::jsonb) ->> $4 = $5
		  AND COALESCE(config, '{}'::jsonb) ?| $6::text[]`,
		tenantID, provider, authType, matchKey, matchValue, keys,
	)
	if err != nil {
		return false, fmt.Errorf("removing integration config keys: %w", err)
	}
	return ct.RowsAffected() == 1, nil
}
