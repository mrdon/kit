package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
)

// digestTTL keeps one digest in the stack at a time.
const digestTTL = 20 * time.Hour

// maxDigestItems keeps the card readable; the rest is a count.
const maxDigestItems = 15

// registerScheduledTasks declares the daily attention digest. It runs in
// the function lane: one REST call and a card, no model.
func (a *App) registerScheduledTasks() {
	scheduler.RegisterScheduledTask(scheduler.ScheduledTask{
		Key:         "invoices.attention_digest",
		Description: "Post the invoicing attention digest for the owner",
		DefaultCron: "40 8 * * *",
		AppliesTo:   a.digestApplies,
		Run: func(ctx context.Context, job models.Job) error {
			_, err := a.RunDigest(ctx, job.TenantID)
			if errors.Is(err, ErrNotConfigured) {
				return nil
			}
			return err
		},
	})
}

// digestApplies: the app is on and the tenant has connected a core.
func (a *App) digestApplies(ctx context.Context, tenantID uuid.UUID) bool {
	if a.pool == nil || !apps.IsEnabled(ctx, tenantID, AppName) {
		return false
	}
	var exists bool
	err := a.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM integrations
		WHERE tenant_id = $1 AND provider = $2 AND auth_type = $3 AND user_id IS NULL)`,
		tenantID, Provider, AuthType).Scan(&exists)
	return err == nil && exists
}

// attentionItem is one entry of list_attention.
type attentionItem struct {
	Kind        string `json:"kind"`
	Description string `json:"description"`
}

// RunDigest asks the core what needs the owner's attention, acting as the
// configured owner through Kit's headless scheduler agent, and posts the
// answer as a briefing card in the owner's stack. Returns whether a card
// was posted. No owner configured, or nothing to report, posts nothing.
func (a *App) RunDigest(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	client, cfg, err := a.clientFor(ctx, tenantID)
	if err != nil {
		return false, err
	}
	if cfg.OwnerSlackUserID == "" || a.cards == nil {
		return false, nil
	}
	res, err := client.Call(ctx, backgroundIdentity(cfg, AgentScheduler), "list_attention", false, struct{}{}, CallOptions{})
	if err != nil {
		return false, fmt.Errorf("listing attention: %w", err)
	}
	var out struct {
		Items []attentionItem `json:"items"`
	}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		return false, fmt.Errorf("decoding attention: %w", err)
	}
	if len(out.Items) == 0 {
		return false, nil
	}
	owner, err := models.GetUserBySlackID(ctx, a.pool, tenantID, cfg.OwnerSlackUserID)
	if err != nil {
		return false, fmt.Errorf("finding owner: %w", err)
	}
	in := CardInput{Title: fmt.Sprintf("Invoicing: %d thing(s) need attention", len(out.Items)),
		Body: digestBody(out.Items), Severity: "notable"}
	if owner != nil {
		in.UserIDs = []uuid.UUID{owner.ID}
	} else {
		in.Roles = []string{models.RoleAdmin}
	}
	expires := time.Now().Add(digestTTL)
	in.ExpiresAt = &expires
	if _, err := a.cards.CreateBriefing(ctx, tenantID, in); err != nil {
		return false, fmt.Errorf("posting attention digest: %w", err)
	}
	return true, nil
}

// digestBody lists the core's one-line descriptions as they are.
func digestBody(items []attentionItem) string {
	var b strings.Builder
	for i, it := range items {
		if i == maxDigestItems {
			fmt.Fprintf(&b, "\n…and %d more. Ask Kit \"what needs attention in invoicing?\"", len(items)-maxDigestItems)
			break
		}
		fmt.Fprintf(&b, "- %s\n", firstNonEmpty(it.Description, it.Kind))
	}
	return b.String()
}
