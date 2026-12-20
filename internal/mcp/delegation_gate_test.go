package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// grant_delegation over MCP files a card and grants nothing: an MCP client
// is a harness, and what it read (an email, a page) must not be able to open
// a mailbox by asking. An agent is refused outright.
func TestGrantDelegationOverMCP_OnlyFilesACard(t *testing.T) {
	w := newFileWorld(t)
	gate := &recordingGate{}
	old := currentGateCreator
	SetGateCreator(gate)
	t.Cleanup(func() { SetGateCreator(old) })

	call := func(c *services.Caller) (string, bool) {
		var req mcp.CallToolRequest
		req.Params.Name = "grant_delegation"
		req.Params.Arguments = map[string]any{"agent": "Events", "permission": "mail.read"}
		res, err := grantDelegationMCP(func(_ context.Context, c *services.Caller, _, _ string) (tools.GateCardPreview, json.RawMessage, string, error) {
			return tools.GateCardPreview{Private: true, GateScopes: tools.GateScopes{UserScopes: []uuid.UUID{c.UserID}}}, json.RawMessage(`{}`), "", nil
		})(auth.WithCaller(w.ctx, c), req)
		if err != nil {
			t.Fatal(err)
		}
		return resultText(res), res.IsError
	}
	out, isErr := call(w.member)
	if isErr || !strings.HasPrefix(out, tools.HaltedPrefix) || len(gate.cards) != 1 || !strings.HasPrefix(gate.cards[0], "grant_delegation ") {
		t.Fatalf("a person's grant = %q (error %v), cards %v; want HALTED and one grant_delegation card", out, isErr, gate.cards)
	}
	agent := *w.member
	agent.AgentUser = true
	if out, isErr := call(&agent); !isErr || len(gate.cards) != 1 {
		t.Fatalf("an agent's grant = %q (error %v), cards %v; want refused with no card", out, isErr, gate.cards)
	}
}
