// What create_decision and update_decision accept from a model that is
// nearly right, on both surfaces. From the first live run: a recommended
// option id wrapped in literal quotes, and a task's "normal" priority
// copied onto a card, each lost a draft.
package cards

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
)

func TestCreateDecision_ReadsQuotedIDsAndTaskPriorityOnBothSurfaces(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	tenantID := newExpiryTenant(t, pool)
	tenant, err := models.GetTenantByID(ctx, pool, tenantID)
	if err != nil || tenant == nil {
		t.Fatalf("loading tenant: %v", err)
	}
	user, err := models.GetOrCreateUser(ctx, pool, tenantID, "U_card_"+uuid.NewString()[:8], "Card Maker", "UTC")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	if _, err := models.GetOrCreateRole(ctx, pool, tenantID, models.RoleMember, "member"); err != nil {
		t.Fatalf("creating role: %v", err)
	}
	if err := models.AssignRole(ctx, pool, tenantID, user.ID, models.RoleMember); err != nil {
		t.Fatalf("assigning role: %v", err)
	}
	svc := &CardService{pool: pool}
	ec := &tools.ExecContext{Ctx: ctx, Pool: pool, Tenant: tenant, User: user}
	caller := ec.Caller()

	args := func(recommended, priority string) map[string]any {
		return map[string]any{
			"title": "Which draft?", "context": "A or B", "role_scopes": []any{models.RoleMember},
			"options": []any{
				map[string]any{"option_id": "use", "label": "Use it"},
				map[string]any{"option_id": "skip", "label": "Skip", "sort_order": 1},
			},
			"recommended_option_id": recommended, "priority": priority,
		}
	}
	surfaces := map[string]func(a map[string]any) (string, bool){
		"agent tool": func(a map[string]any) (string, bool) {
			raw, _ := json.Marshal(a)
			out, err := handleCreateDecision(svc)(ec, raw)
			if err != nil {
				return err.Error(), true
			}
			return out, false
		},
		"mcp": func(a map[string]any) (string, bool) {
			var req mcp.CallToolRequest
			req.Params.Name, req.Params.Arguments = ToolCreateDecision, a
			res, err := mcpCreateDecision(svc)(auth.WithCaller(ctx, caller), req)
			if err != nil {
				t.Fatalf("mcp create_decision: %v", err)
			}
			var text strings.Builder
			for _, part := range res.Content {
				if tc, ok := part.(mcp.TextContent); ok {
					text.WriteString(tc.Text)
				}
			}
			return text.String(), res.IsError
		},
	}
	for name, create := range surfaces {
		t.Run(name, func(t *testing.T) {
			out, failed := create(args(`"use"`, "normal"))
			if failed {
				t.Fatalf(`recommended_option_id "\"use\"" with priority "normal" was refused: %s`, out)
			}
			id, err := uuid.Parse(out[strings.Index(out, "[")+1 : strings.Index(out, "]")])
			if err != nil {
				t.Fatalf("no card id in %q", out)
			}
			card, err := svc.Get(ctx, caller, id)
			if err != nil {
				t.Fatalf("reading the card back: %v", err)
			}
			if card.Decision.RecommendedOptionID != "use" || card.Decision.Priority != DecisionPriorityMedium {
				t.Errorf("card recommends %q at priority %q, want use / medium",
					card.Decision.RecommendedOptionID, card.Decision.Priority)
			}

			// A wrong id is still refused, and the refusal says what the
			// ids are so the next attempt can be right.
			out, failed = create(args("approve", "high"))
			if !failed || !strings.Contains(out, "use, skip") {
				t.Errorf("a recommended id that is not an option: failed=%v %q, want an error listing use, skip", failed, out)
			}
			out, failed = create(args("use", "blocker"))
			if !failed || !strings.Contains(out, "low, medium or high") {
				t.Errorf("priority blocker: failed=%v %q, want an error naming the three card priorities", failed, out)
			}
		})
	}

	// The schema both surfaces publish makes priority an enum.
	for _, meta := range cardsTools {
		if meta.Name != ToolCreateDecision && meta.Name != ToolUpdateDecision {
			continue
		}
		props, _ := meta.Schema["properties"].(map[string]any)
		prio, _ := props["priority"].(map[string]any)
		if enum, _ := prio["enum"].([]string); strings.Join(enum, ",") != "low,medium,high" {
			t.Errorf("%s priority schema = %v, want an enum of low, medium, high", meta.Name, prio)
		}
	}
}
