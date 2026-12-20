package widget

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

// A widget message comes from an anonymous visitor on a public site, with
// no session and no signed-in user to stamp anything. Its model calls
// still go out on the key of the tenant whose widget it is.
func TestWidgetChat_ModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	llmkeystest.CheckEntries(t, pool, llmkeystest.Entry{
		Name: "widget chat",
		Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, _ *models.User) {
			svc := New(pool, agent.NewAgent(pool, llm, nil, "http://kit.test"), nil)
			err := svc.Chat(context.Background(), ChatInput{
				Auth:           &AuthResult{Tenant: tenant, Token: &models.WidgetToken{ID: uuid.New(), TenantID: tenant.ID}},
				ConversationID: uuid.NewString(),
				Message:        "are you open on Sunday?",
			})
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
		},
	})
}
