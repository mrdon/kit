package llmkeys

import (
	"context"
	"errors"
	"fmt"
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

// ErrClearNeedsApproval is returned when the tenant's key would be deleted
// outside an approved clear_anthropic_key call.
var ErrClearNeedsApproval = errors.New(
	"removing the Anthropic key needs approval: ask Kit to clear the Anthropic key, then approve the card it files")

// requireApproval is the guard on every delete of an anthropic
// integration row. Only tools.Registry puts an approval token on a
// context, when it dispatches a gated tool somebody approved, so the
// clear_anthropic_key handler is the one way to the delete; the console's
// generic "remove integration" button and any future caller are refused.
func requireApproval(ctx context.Context) error {
	if _, _, ok := approval.FromCtx(ctx); !ok {
		return ErrClearNeedsApproval
	}
	return nil
}

func init() {
	models.GuardIntegrationDelete(Provider, requireApproval)
}

// Clear deletes the tenant's key so its calls go back to the global key.
// It reports false when there was no key. ctx must carry the approval
// token of an approved clear_anthropic_key call.
func Clear(ctx context.Context, pool *pgxpool.Pool, tenantID, callerUserID uuid.UUID, isAdmin bool) (bool, error) {
	if err := requireApproval(ctx); err != nil {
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
