package task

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

// Email intake reads a person's mail into an agent run. This drives the
// run itself (the mailbox search before it needs an IMAP server and calls
// no model) from a bare context: the triage goes out on the tenant's key.
func TestEmailIntakeRun_ModelCallsUseTheTenantsKey(t *testing.T) {
	pool := testdb.Open(t)
	enc := llmkeystest.Encryptor(t)
	llmkeystest.CheckEntries(t, pool, llmkeystest.Entry{
		Name: "email intake",
		Run: func(t *testing.T, llm *anthropic.Client, tenant *models.Tenant, user *models.User) {
			a := &TaskApp{agent: agent.NewAgent(pool, llm, nil, "http://kit.test")}
			in := models.EmailIntake{ID: uuid.New(), TenantID: tenant.ID, UserID: user.ID}
			err := a.runIntakeAgent(context.Background(), pool, enc, *tenant, user, in,
				"## Received emails to review\n\n- From: Hops Co. Subject: Your order shipped")
			if err != nil {
				t.Fatalf("runIntakeAgent: %v", err)
			}
		},
	})
}
