package chat

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// Console chat, card/scoped chat and device chat each run Kit's loop for
// one tenant. Whatever context the HTTP adapter hands them, their model
// calls go out on that tenant's Anthropic key.
func TestChatEntryPoints_ModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	noEmit := func(EventType, any) error { return nil }
	loop := func(llm *anthropic.Client) *agent.Agent { return agent.NewAgent(pool, llm, nil, "http://kit.test") }

	llmkeystest.CheckEntries(t, pool,
		llmkeystest.Entry{Name: "console quick chat", Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, user *models.User) {
			if err := Execute(context.Background(), ExecuteInput{
				Pool: pool, Agent: loop(llm), Tenant: tenant, User: user,
				Text: "what's on tonight?", ClientSessionID: uuid.NewString(),
			}, noEmit); err != nil {
				t.Fatalf("Execute: %v", err)
			}
		}},
		llmkeystest.Entry{Name: "chat scoped to an app object", Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, user *models.User) {
			if err := Execute(context.Background(), ExecuteInput{
				Pool: pool, Agent: loop(llm), Tenant: tenant, User: user, Text: "make the title bigger",
				Scope: &Scope{App: "posters", Kind: "poster", ID: uuid.NewString(), AllowedTools: []string{"reply_in_thread"}, Model: "claude-test"},
			}, noEmit); err != nil {
				t.Fatalf("Execute: %v", err)
			}
		}},
		llmkeystest.Entry{Name: "device chat", Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, _ *models.User) {
			device, err := models.CreateActor(context.Background(), pool, tenant.ID, models.ActorKindDevice, "Bar iPad", []string{"kit.chat"}, nil)
			if err != nil {
				t.Fatalf("creating device: %v", err)
			}
			if err := models.AssignActorRole(context.Background(), pool, tenant.ID, device.ID, models.RoleMember); err != nil {
				t.Fatalf("assigning role: %v", err)
			}
			if err := ExecuteDevice(context.Background(), DeviceInput{
				Pool: pool, Agent: loop(llm), Tenant: tenant, Device: device,
				Text: "what's on tap?", ClientSessionID: uuid.NewString(),
			}, noEmit); err != nil {
				t.Fatalf("ExecuteDevice: %v", err)
			}
		}},
	)
}
