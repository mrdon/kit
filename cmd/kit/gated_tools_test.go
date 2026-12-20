package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
)

// The executor that runs a tool once its approval card is answered starts
// from the resolve request, long after the run that asked. A tool it runs
// may call the model (create_job classifies the job to pick its model):
// that call goes out on the tenant's key.
func TestApprovedToolExecutor_ModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	enc := llmkeystest.Encryptor(t)
	svc := services.New(pool, enc, "http://kit.test", nil)
	llmkeystest.CheckEntries(t, pool, llmkeystest.Entry{
		Name: "approved gate executor",
		Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, user *models.User) {
			caller := &services.Caller{
				TenantID: tenant.ID, UserID: user.ID, Identity: user.SlackUserID,
				Roles: []string{models.RoleMember, models.RoleAdmin}, IsAdmin: true, Timezone: "UTC",
			}
			args, _ := json.Marshal(map[string]any{
				"description": "Post the weekly tap list", "cron_expr": "0 9 * * 1", "channel_id": "C0KEYSTAMP", "scope": "user",
			})
			run := buildResolveToolExecutor(pool, svc, enc, nil, llm)
			out, _, err := run(context.Background(), caller, uuid.New(), uuid.New(), "create_job", args)
			if err != nil {
				t.Fatalf("executing the approved tool: %v (%s)", err, out)
			}
		},
	})
}

// The card service decides from this table whether an option's tool needs a
// person's approval. send_email is registered only for a caller with a
// mailbox, so it is not in the registry the snapshot is read from: it must
// still read as gated, and so must any name the snapshot has never seen.
func TestToolPolicyLookup_FailsClosed(t *testing.T) {
	lookup := toolPolicyLookup(snapshotToolPolicies(context.Background()))
	if got := lookup("send_email"); got != tools.PolicyGate {
		t.Errorf("send_email policy = %q, want gate", got)
	}
	if got := lookup("a_tool_nobody_registered"); got != tools.PolicyGate {
		t.Errorf("an unknown tool's policy = %q, want gate", got)
	}
	if got := lookup("create_task"); got == tools.PolicyGate {
		t.Errorf("create_task is gated: the table lost its ordinary tools")
	}
}

// Kit's own loop or an MCP client can write a decision card with a send_email
// option (create_decision), but it must not be able to answer it itself: a
// send goes out only when a person taps the card.
func TestSelfCreatedSendEmailCard_CannotBeSelfResolved(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	tenant, err := models.UpsertTenant(ctx, pool, "T_"+uuid.NewString()[:8], "selfresolve", "x", models.SanitizeSlug("selfresolve-"+uuid.NewString(), "T"), nil, nil)
	if err != nil {
		t.Fatalf("tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	user, err := models.GetOrCreateUser(ctx, pool, tenant.ID, "U_"+uuid.NewString()[:8], "Self Resolver", "")
	if err != nil {
		t.Fatalf("user: %v", err)
	}
	roleNames, _ := models.GetUserRoleNames(ctx, pool, tenant.ID, user.ID)
	roleIDs, _ := models.GetUserRoleIDs(ctx, pool, tenant.ID, user.ID)
	caller := &services.Caller{TenantID: tenant.ID, UserID: user.ID, Identity: user.SlackUserID, Roles: roleNames, RoleIDs: roleIDs}

	svc := cards.NewService(pool)
	svc.ConfigurePolicyLookup(toolPolicyLookup(snapshotToolPolicies(ctx)))
	args, _ := json.Marshal(map[string]any{"to": []string{"x@example.test"}, "subject": "hi", "body": "hi"})
	card, err := svc.CreateDecision(ctx, caller, cards.CardCreateInput{
		Title: "Send it", UserScopes: []uuid.UUID{user.ID},
		Decision: &cards.DecisionCreateInput{Options: []cards.DecisionOption{
			{OptionID: "go", Label: "Send", ToolName: "send_email", ToolArguments: args},
		}},
	})
	if err != nil {
		t.Fatalf("creating the card: %v", err)
	}
	// The agent tool and the MCP tool both resolve through this entry point.
	if _, err := svc.ResolveDecisionFromAgent(ctx, caller, card.ID, "go", nil); !errors.Is(err, cards.ErrGatedResolveFromAgent) {
		t.Fatalf("self-resolving a send_email card: err = %v, want ErrGatedResolveFromAgent", err)
	}
}
