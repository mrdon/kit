package events

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// Shift notices are DMs to the mapped person. A named agent works no
// shifts and has no Slack account, so it can't be mapped to a Square team
// member. The check runs before any lookup (the App here has no pool).
func TestSetStaffMapping_RefusesAnAgent(t *testing.T) {
	_, err := setStaffMapping(context.Background(), &App{}, uuid.New(), "TM123", models.AgentSlackID(uuid.New()))
	if err == nil || !strings.Contains(err.Error(), "agent") {
		t.Fatalf("mapping an agent to a team member: err = %v, want a refusal", err)
	}
}
