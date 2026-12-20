package llmkeys

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/tools/approval"
)

// Status is what may be shown about a tenant's key: where calls go and
// the last four characters, never the key.
type Status struct {
	Source anthropic.KeySource
	// Suffix is the tenant key's last four characters; empty on the
	// global key.
	Suffix string
	// SetAt is when the key was last saved.
	SetAt time.Time
	// RejectedAt is set once Anthropic has refused the key.
	RejectedAt     string
	RejectedStatus int
}

// GetStatus reads a tenant's key status from the non-secret config. It
// never touches the encrypted key.
func GetStatus(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (Status, error) {
	integ, err := models.GetIntegration(ctx, pool, tenantID, Provider, AuthType, nil)
	if err != nil {
		return Status{}, fmt.Errorf("loading the Anthropic key status: %w", err)
	}
	if integ == nil {
		return Status{Source: anthropic.KeySourceGlobal}, nil
	}
	st := Status{Source: anthropic.KeySourceTenant, SetAt: integ.UpdatedAt}
	st.Suffix, _ = integ.Config[ConfigKeySuffix].(string)
	st.RejectedAt, _ = integ.Config[ConfigRejectedAt].(string)
	if n, ok := integ.Config[ConfigRejectedStatus].(float64); ok {
		st.RejectedStatus = int(n)
	}
	return st, nil
}

// IntegrationsURL is the console page where an admin replaces or removes
// the workspace's key. It works without any model call, which matters
// when the reason for going there is a key Anthropic rejects. Empty when
// the base URL or slug is unknown.
func IntegrationsURL(baseURL, tenantSlug string) string {
	if baseURL == "" || tenantSlug == "" {
		return ""
	}
	return strings.TrimRight(baseURL, "/") + "/" + tenantSlug + "/web/admin/integrations"
}

// ErrClearNeedsApproval is returned when the tenant's key would be deleted
// outside an approved clear_anthropic_key call.
var ErrClearNeedsApproval = errors.New(
	"removing the Anthropic key needs approval: ask Kit to clear the Anthropic key, then approve the card it files")

// requireApprovedClear is the guard on every delete of an anthropic
// integration row, whoever calls models.DeleteIntegration. An approval
// token on the context is not enough (anything can mint one): the token
// must name a card that is, right now, this tenant's gate card for
// clear_anthropic_key in the middle of being resolved with that token.
// Only cards.ResolveDecision puts a card in that state, after an admin
// approved it, so the approved tool handler is the one way to the delete.
func requireApprovedClear(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) error {
	cardID, resolveToken, ok := approval.FromCtx(ctx)
	if !ok || pool == nil {
		return ErrClearNeedsApproval
	}
	var approved bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM app_cards c
			JOIN app_card_decisions d ON d.card_id = c.id AND d.tenant_id = c.tenant_id
			JOIN app_card_decision_options o
			  ON o.card_id = c.id AND o.tenant_id = c.tenant_id AND o.option_id = d.resolved_option_id
			WHERE c.tenant_id = $1 AND c.id = $2
			  AND c.state = 'resolving'
			  AND d.is_gate_artifact AND d.built_by_gate
			  AND d.resolve_token = $3
			  AND o.tool_name = $4
		)`, tenantID, cardID, resolveToken, ToolClearKey).Scan(&approved)
	if err != nil {
		return fmt.Errorf("checking the approval to clear the Anthropic key: %w", err)
	}
	if !approved {
		return ErrClearNeedsApproval
	}
	return nil
}

func init() {
	models.GuardIntegrationDelete(Provider, requireApprovedClear)
}

// Clear deletes the tenant's key so its calls go back to the global key.
// It reports false when there was no key. It is safe to export: the
// delete it makes goes through the same guard as every other, so it does
// nothing unless ctx carries the approval of this tenant's own
// clear_anthropic_key card.
func Clear(ctx context.Context, pool *pgxpool.Pool, tenantID, callerUserID uuid.UUID, isAdmin bool) (bool, error) {
	if err := requireApprovedClear(ctx, pool, tenantID); err != nil {
		return false, err
	}
	integ, err := models.GetIntegration(ctx, pool, tenantID, Provider, AuthType, nil)
	if err != nil {
		return false, fmt.Errorf("loading the Anthropic key: %w", err)
	}
	if integ == nil {
		Invalidate(tenantID)
		return false, nil
	}
	if err := models.DeleteIntegration(ctx, pool, tenantID, integ.ID, callerUserID, isAdmin); err != nil {
		return false, fmt.Errorf("clearing the Anthropic key: %w", err)
	}
	Invalidate(tenantID)
	return true, nil
}
