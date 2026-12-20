package agents

// Rows and queries for agent_config_versions. Every query filters on
// tenant_id.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const versionColumns = `v.id, v.version, v.config, v.summary, v.note, v.source, v.changed_by,
	COALESCE(u.display_name, ''), v.restored_from, v.created_at`

const versionFrom = ` FROM agent_config_versions v
	LEFT JOIN users u ON u.id = v.changed_by AND u.tenant_id = v.tenant_id `

func scanVersion(row pgx.Row) (*ConfigVersion, error) {
	v := &ConfigVersion{}
	var raw []byte
	err := row.Scan(&v.ID, &v.Version, &raw, &v.Summary, &v.Note, &v.Source, &v.ChangedBy,
		&v.ChangedByName, &v.RestoredFrom, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("scanning agent version: %w", err)
	}
	if v.Config, err = decodeConfig(raw); err != nil {
		return nil, err
	}
	return v, nil
}

func latestVersion(ctx context.Context, q querier, tenantID, agentID uuid.UUID) (*ConfigVersion, error) {
	return scanVersion(q.QueryRow(ctx, `SELECT `+versionColumns+versionFrom+`
		WHERE v.tenant_id = $1 AND v.agent_user_id = $2
		ORDER BY v.version DESC LIMIT 1`, tenantID, agentID))
}

func getVersion(ctx context.Context, q querier, tenantID, agentID uuid.UUID, version int) (*ConfigVersion, error) {
	return scanVersion(q.QueryRow(ctx, `SELECT `+versionColumns+versionFrom+`
		WHERE v.tenant_id = $1 AND v.agent_user_id = $2 AND v.version = $3`, tenantID, agentID, version))
}

// maxVersionsListed bounds a history listing; an agent edited more often
// than this shows its newest.
const maxVersionsListed = 200

func listVersions(ctx context.Context, q querier, tenantID, agentID uuid.UUID) ([]ConfigVersion, error) {
	rows, err := q.Query(ctx, `SELECT `+versionColumns+versionFrom+`
		WHERE v.tenant_id = $1 AND v.agent_user_id = $2
		ORDER BY v.version DESC LIMIT $3`, tenantID, agentID, maxVersionsListed)
	if err != nil {
		return nil, fmt.Errorf("listing agent versions: %w", err)
	}
	defer rows.Close()
	out := []ConfigVersion{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func insertVersion(ctx context.Context, q querier, tenantID, agentID uuid.UUID, v *ConfigVersion) error {
	raw, err := json.Marshal(v.Config)
	if err != nil {
		return fmt.Errorf("encoding configuration: %w", err)
	}
	err = q.QueryRow(ctx, `
		INSERT INTO agent_config_versions (tenant_id, agent_user_id, version, config, summary, note,
			source, changed_by, restored_from)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, created_at`,
		tenantID, agentID, v.Version, raw, v.Summary, v.Note, v.Source, v.ChangedBy, v.RestoredFrom,
	).Scan(&v.ID, &v.CreatedAt)
	if err != nil {
		return fmt.Errorf("writing agent version: %w", err)
	}
	return nil
}

// versionsInForce maps each run to the configuration version that was in
// force when it started: the newest one written before then. A run from
// before the agent had any history is left out.
func versionsInForce(ctx context.Context, q querier, tenantID uuid.UUID, runIDs []uuid.UUID) (map[uuid.UUID]int, error) {
	out := map[uuid.UUID]int{}
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `
		SELECT r.id, `+versionInForceSQL+`
		FROM agent_runs r WHERE r.tenant_id = $1 AND r.id = ANY($2)`, tenantID, runIDs)
	if err != nil {
		return nil, fmt.Errorf("finding versions in force: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var version *int
		if err := rows.Scan(&id, &version); err != nil {
			return nil, fmt.Errorf("scanning version in force: %w", err)
		}
		if version != nil {
			out[id] = *version
		}
	}
	return out, rows.Err()
}

// versionInForceSQL is a scalar subquery over an agent_runs row aliased r.
const versionInForceSQL = `(SELECT v.version FROM agent_config_versions v
	WHERE v.tenant_id = r.tenant_id AND v.agent_user_id = r.agent_user_id
	  AND v.created_at <= COALESCE(r.started_at, r.created_at)
	ORDER BY v.version DESC LIMIT 1)`
