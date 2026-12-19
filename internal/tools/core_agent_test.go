package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// A named agent has no Slack account, so dm_user refuses its synthetic id
// before touching Slack (ec.Slack is nil here: reaching it would panic)
// and says how to give an agent work instead.
func TestDMUser_RefusesAnAgentRecipient(t *testing.T) {
	input, _ := json.Marshal(map[string]string{
		"user_id": models.AgentSlackID(uuid.New()),
		"text":    "can you write the promo?",
	})
	out, err := dmUserHandler(&ExecContext{Ctx: context.Background()}, input)
	if err == nil {
		t.Fatalf("dm_user to an agent should be an error, got %q", out)
	}
	if !strings.Contains(err.Error(), "assign it a task") {
		t.Errorf("error should say to assign a task instead, got %q", err)
	}
}
