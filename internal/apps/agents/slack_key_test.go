package agents

// The per-tenant Anthropic key on the Slack paths named agents added: a
// message addressed to an agent by name (Kit's loop narrowed to the
// handoff, on the small model) and the agent runs the handoff starts.

import (
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
)

func TestSlack_MessageNamingAnAgentAndItsRunsUseTheTenantsKey(t *testing.T) {
	w := newWorld(t)
	api := w.withKeys()
	slack := w.useFakeSlack()
	copywriter := w.agent("Copywriter")
	noUnstamped := llmkeystest.WatchUnstamped(t)

	var kitCalls, runCalls int
	w.llm.route = func(req anthropic.Request) (anthropic.Response, bool) {
		if isAgentRun(req) {
			runCalls++
			return callTool(toolFinishTaskRun, finish(OutcomeDone, "Drafted.")), true
		}
		kitCalls++
		if strings.Contains(requestText(t, req), `"type":"tool_result"`) {
			return callTool(toolReplyInThread, map[string]any{"text": "Copywriter is on it."}), true
		}
		return callTool(toolHandoff, map[string]any{
			"agent": "Copywriter",
			"tasks": []any{map[string]any{"title": "Trivia post", "description": "One post for trivia night."}},
		}), true
	}

	// The handler is wired as cmd/kit wires it: the loop and encryptor
	// that can open the tenant's key. It starts from a bare context.
	app := w.slackApp()
	app.Agent, app.Encryptor = instance.agent, instance.enc
	app.HandleSlackEvent(w.tenant.SlackTeamID, slackEventJSON(t, map[string]string{
		"type": "app_mention", "user": w.slackID(w.maya.UserID), "channel": "C0KEYS",
		"ts": "1700002000.000001", "text": "<@U0KIT> Copywriter, a post for trivia night",
	}), "app_mention")

	if kitCalls == 0 {
		t.Fatal("the named message never reached the model")
	}
	if got := w.tasksAssignedTo(copywriter); len(got) != 1 {
		t.Fatalf("tasks handed to the Copywriter = %q, want one", got)
	}
	w.runDue()
	if runCalls == 0 {
		t.Fatal("the handed-off task never ran")
	}
	if run := w.onlyRun(); run.KeySource != "tenant" || run.KeySuffix != "5151" {
		t.Errorf("run recorded key_source=%q key_suffix=%q, want tenant/5151", run.KeySource, run.KeySuffix)
	}

	keys := api.seen()
	if len(keys) != kitCalls+runCalls {
		t.Fatalf("model calls = %d, key-recording front saw %d", kitCalls+runCalls, len(keys))
	}
	for i, k := range keys {
		if k != testTenantKey {
			t.Errorf("model call %d used %q, want the tenant's key", i+1, k)
		}
	}
	noUnstamped()
	if len(slack.all()) == 0 {
		t.Error("nothing reached Slack: the run should at least have marked the asking message")
	}
}
