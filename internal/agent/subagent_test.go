package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// The subagent's tools run in the parent's context: its Slack client and
// thread, its gate banner, subject and policy (with only the tool list
// narrowed).
func TestSubagentExecContextCarriesTheParents(t *testing.T) {
	slack := kitslack.NewDryRunClient("xoxb-test")
	subject, taskID := uuid.New(), uuid.New()
	parent := &JobContext{
		ID: uuid.New(), Label: "Triager", GateBanner: "FROM MAIL", SubjectUserID: &subject, RunTaskID: &taskID,
		Policy: &models.Policy{AllowedTools: &[]string{"bash", "get_slack_messages"}, ForceGate: []string{"send_email"}},
	}
	a := &Agent{}
	ec := a.subagentExecContext(context.Background(), SubagentInput{
		Tenant: &models.Tenant{}, User: &models.User{}, Session: &models.Session{}, Job: parent,
		Slack: slack, Channel: "C1", ThreadTS: "1.2", MessageTS: "1.1", Tools: []string{"get_slack_messages"},
	})
	if ec.Slack != slack || ec.Channel != "C1" || ec.ThreadTS != "1.2" || ec.MessageTS != "1.1" {
		t.Errorf("Slack coordinates not carried: %v %q %q %q", ec.Slack, ec.Channel, ec.ThreadTS, ec.MessageTS)
	}
	if ec.GateBanner != "FROM MAIL" || ec.SubjectUserID != &subject || ec.RunTaskID != &taskID || *ec.TaskID != parent.ID {
		t.Error("gate banner, subject, run task or job not carried")
	}
	if got := *ec.JobPolicy.AllowedTools; len(got) != 1 || got[0] != "get_slack_messages" {
		t.Errorf("allowed tools = %v, want the narrowed list", got)
	}
	if len(ec.JobPolicy.ForceGate) != 1 || ec.JobPolicy.ForceGate[0] != "send_email" {
		t.Errorf("force_gate = %v, want the parent's kept", ec.JobPolicy.ForceGate)
	}
	if got := *parent.Policy.AllowedTools; len(got) != 2 {
		t.Errorf("the parent's own policy was narrowed: %v", got)
	}
}

// A tool that panics costs the subagent that one call, not the process.
func TestSubagentToolPanicBecomesAnErrorResult(t *testing.T) {
	reg := tools.NewRegistry(context.Background(), nil, true)
	reg.Register(tools.Def{Name: "boom", Schema: map[string]any{"type": "object"}, DenyCallerGate: true,
		Handler: func(*tools.ExecContext, json.RawMessage) (string, error) { panic("nil pointer, say") }})
	reg.Register(tools.Def{Name: "fine", Schema: map[string]any{"type": "object"}, DenyCallerGate: true,
		Handler: func(*tools.ExecContext, json.RawMessage) (string, error) { return "all good", nil }})
	resp := &anthropic.Response{Content: []anthropic.Content{
		{Type: "tool_use", ID: "t1", Name: "boom", Input: map[string]any{}},
		{Type: "tool_use", ID: "t2", Name: "fine", Input: map[string]any{}},
	}}
	results := (&Agent{}).subagentTools(&tools.ExecContext{Ctx: context.Background()}, reg, resp)
	if len(results) != 2 {
		t.Fatalf("%d results, want one per call", len(results))
	}
	if got, _ := results[0].Content.(string); !strings.Contains(got, "boom failed unexpectedly") || strings.Contains(got, "nil pointer") {
		t.Errorf("panicking call result = %q", got)
	}
	if got, _ := results[1].Content.(string); got != "all good" {
		t.Errorf("the call after the panic = %q", got)
	}
}
