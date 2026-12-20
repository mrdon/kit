package agents

// Rows and queries for agent_review_digests. Every query filters on
// tenant_id.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/services"
)

const digestColumns = `g.id, g.agent_user_id, COALESCE(u.display_name, ''), g.window_start, g.window_end,
	g.stats, g.observations, g.proposals, g.card_id, g.model, g.cost_usd::float8, g.key_source, g.created_at`

const digestFrom = ` FROM agent_review_digests g
	JOIN users u ON u.id = g.agent_user_id AND u.tenant_id = g.tenant_id `

func scanDigest(row pgx.Row) (*Digest, error) {
	d := &Digest{}
	var stats, proposals []byte
	err := row.Scan(&d.ID, &d.AgentUserID, &d.AgentName, &d.WindowStart, &d.WindowEnd, &stats,
		&d.Observations, &proposals, &d.CardID, &d.Model, &d.CostUSD, &d.KeySource, &d.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("scanning agent review: %w", err)
	}
	if err := json.Unmarshal(stats, &d.Stats); err != nil {
		return nil, fmt.Errorf("decoding review counts: %w", err)
	}
	if err := json.Unmarshal(proposals, &d.Proposals); err != nil {
		return nil, fmt.Errorf("decoding review proposals: %w", err)
	}
	if d.Proposals == nil {
		d.Proposals = []Proposal{}
	}
	return d, nil
}

func latestDigest(ctx context.Context, q querier, tenantID, agentID uuid.UUID) (*Digest, error) {
	return scanDigest(q.QueryRow(ctx, `SELECT `+digestColumns+digestFrom+`
		WHERE g.tenant_id = $1 AND g.agent_user_id = $2
		ORDER BY g.created_at DESC LIMIT 1`, tenantID, agentID))
}

func getDigest(ctx context.Context, q querier, tenantID, agentID, id uuid.UUID) (*Digest, error) {
	return scanDigest(q.QueryRow(ctx, `SELECT `+digestColumns+digestFrom+`
		WHERE g.tenant_id = $1 AND g.agent_user_id = $2 AND g.id = $3`, tenantID, agentID, id))
}

func insertDigest(ctx context.Context, q querier, tenantID uuid.UUID, d *Digest) error {
	stats, err := json.Marshal(d.Stats)
	if err != nil {
		return fmt.Errorf("encoding review counts: %w", err)
	}
	if d.Proposals == nil {
		d.Proposals = []Proposal{}
	}
	proposals, err := json.Marshal(d.Proposals)
	if err != nil {
		return fmt.Errorf("encoding review proposals: %w", err)
	}
	err = q.QueryRow(ctx, `
		INSERT INTO agent_review_digests (tenant_id, agent_user_id, window_start, window_end, stats,
			observations, proposals, model, cost_usd, key_source)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, created_at`,
		tenantID, d.AgentUserID, d.WindowStart, d.WindowEnd, stats, d.Observations, proposals,
		d.Model, d.CostUSD, d.KeySource).Scan(&d.ID, &d.CreatedAt)
	if err != nil {
		return fmt.Errorf("saving agent review: %w", err)
	}
	return nil
}

// Review returns an agent's latest stored review, or one by id, with its
// proposals. nil when there is none. Admin only.
func (s *AgentService) Review(ctx context.Context, c *services.Caller, ref string, id *uuid.UUID) (*Digest, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	if id != nil {
		return getDigest(ctx, s.pool, c.TenantID, a.UserID, *id)
	}
	return latestDigest(ctx, s.pool, c.TenantID, a.UserID)
}
