package services

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mrdon/kit/internal/models"
)

// A thinking block's signature (and a redacted block's payload) is opaque
// base64: it is left out of a rendered event, and everything a person
// can read stays.
func TestFormatSessionEvent_OmitsThinkingSignatures(t *testing.T) {
	sig := strings.Repeat("QUJD", 200)
	data, _ := json.Marshal(map[string]any{"content": []any{
		map[string]any{"type": "thinking", "thinking": "The card needs two options.", "signature": sig},
		map[string]any{"type": "redacted_thinking", "data": sig},
		map[string]any{"type": "tool_use", "id": "toolu_1", "name": "create_decision", "input": map[string]any{"title": "Which draft?"}},
	}})
	line := FormatSessionEvent(&models.SessionEvent{EventType: models.EventTypeAssistantTurn, Data: data, CreatedAt: time.Unix(0, 0)})
	if strings.Contains(line, "QUJD") || strings.Contains(line, "signature") {
		t.Errorf("the rendered event still carries a signature:\n%s", line)
	}
	for _, want := range []string{"The card needs two options.", "create_decision", "Which draft?", "redacted_thinking"} {
		if !strings.Contains(line, want) {
			t.Errorf("the rendered event lost %q:\n%s", want, line)
		}
	}

	// An event with no thinking in it is rendered exactly as stored.
	plain := json.RawMessage(`{"zebra":1,"apple":{"signature_free":true}}`)
	if got := FormatSessionEvent(&models.SessionEvent{EventType: "tool_results", Data: plain, CreatedAt: time.Unix(0, 0)}); !strings.HasSuffix(got, string(plain)) {
		t.Errorf("an event without thinking was rewritten: %s", got)
	}
}

func TestFormatAgentRunDetail_TokenLineIncludesCachedInput(t *testing.T) {
	out := FormatAgentRunDetail(AgentRunView{
		ID: "r1", AgentName: "Drafter", Status: "completed", CostUSD: 0.0123,
		TokensIn: 1200, TokensOut: 340, TokensCacheRead: 56000, TokensCacheWrite: 7800,
	}, "")
	if want := "Cost: $0.0123 (1200 tokens in, 340 out; cached input: 56000 read, 7800 written)"; !strings.Contains(out, want) {
		t.Errorf("run detail is missing %q:\n%s", want, out)
	}
}
