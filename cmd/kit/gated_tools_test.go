package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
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
