package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/agents/sandboxfake"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

type previewGate struct {
	previews []tools.GateCardPreview
	args     []json.RawMessage
	ids      []uuid.UUID
}

func (g *previewGate) CreateGateCardForCaller(_ context.Context, _ *services.Caller, _ string, args json.RawMessage, p tools.GateCardPreview) (uuid.UUID, string, error) {
	id := uuid.New()
	g.previews, g.args, g.ids = append(g.previews, p), append(g.args, args), append(g.ids, id)
	return id, "", nil
}

var uuidRE = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// The script tools over MCP behave as they do for the agent: the same
// service methods, the same text, and approve_script only ever files
// Kit's own card.
func TestScriptToolsOverMCP(t *testing.T) {
	w := newFileWorld(t)
	services.SetScriptSandbox(agents.ScriptSandbox(sandboxfake.New(t)))
	t.Cleanup(func() { services.SetScriptSandbox(nil) })
	gate := &previewGate{}
	old := currentGateCreator
	SetGateCreator(gate)
	t.Cleanup(func() { SetGateCreator(old) })

	call := func(c *services.Caller, name string, args map[string]any) (string, bool) {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = name
		req.Params.Arguments = args
		h := scriptMCPHandler(name, w.pool, w.svc)
		switch name {
		case services.ApproveScriptTool.Name:
			h = approveScriptMCP(w.svc)
		case "create_job", "update_job":
			h = withScriptJobs(jobMCPHandler)(name, w.pool, w.svc, nil)
		}
		res, err := h(auth.WithCaller(w.ctx, c), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return resultText(res), res.IsError
	}

	out, isErr := call(w.admin, "save_script", map[string]any{
		"name": "hello", "scope": "tenant", "description": "Says hello",
		"source": "print('hello from mcp')\n",
	})
	if isErr || !strings.Contains(out, "Saved draft version 1") {
		t.Fatalf("save_script = %q (error %v)", out, isErr)
	}
	id := uuidRE.FindString(out)
	if out, isErr := call(w.member, "save_script", map[string]any{"name": "x", "scope": "tenant", "description": "d", "source": "print(1)\n"}); !isErr {
		t.Errorf("a member saved a tenant script over MCP: %q", out)
	}
	if out, isErr := call(w.admin, "run_script", map[string]any{"script_id": id}); !isErr || !strings.Contains(out, "no approved version") {
		t.Errorf("a draft ran over MCP: %q", out)
	}

	// approve_script: a card and HALTED, nothing approved. The card is
	// Kit's, with the sample run on it; nothing the caller sends is shown.
	out, isErr = call(w.admin, "approve_script", map[string]any{"script_id": id, "version": 1, "body": "trust me", "sample_output": "fine"})
	if isErr || !strings.HasPrefix(out, tools.HaltedPrefix) || len(gate.previews) != 1 {
		t.Fatalf("approve_script over MCP = %q (error %v), %d cards", out, isErr, len(gate.previews))
	}
	p := gate.previews[0]
	if !strings.Contains(p.Body, "hello from mcp") || strings.Contains(p.Body, "trust me") || !strings.Contains(p.Title, "hello") {
		t.Errorf("the card is not Kit's own: %q\n%s", p.Title, p.Body)
	}
	if strings.Contains(string(gate.args[0]), "trust me") {
		t.Errorf("caller text reached the card's stored arguments: %s", gate.args[0])
	}
	var bound uuid.UUID
	var status string
	if err := w.pool.QueryRow(w.ctx, `
		SELECT v.card_id, s.status FROM script_versions v JOIN scripts s ON s.tenant_id = v.tenant_id AND s.id = v.script_id
		WHERE v.tenant_id = $1 AND v.script_id = $2`, w.tenantID, id).Scan(&bound, &status); err != nil {
		t.Fatal(err)
	}
	if bound != gate.ids[0] || status != "draft" {
		t.Errorf("after approve_script over MCP: bound to %s (card %s), status %s", bound, gate.ids[0], status)
	}
	if out, isErr := call(w.member, "approve_script", map[string]any{"script_id": id, "version": 1}); !isErr || len(gate.previews) != 1 {
		t.Errorf("a member asked for approval of a tenant script: %q", out)
	}
	// The operation itself, reached directly, approves nothing.
	if _, err := w.svc.Scripts.Approve(w.ctx, w.admin, services.ScriptRef{ID: id}, 1); !errors.Is(err, services.ErrScriptNeedsApproval) {
		t.Errorf("Approve with no approval on the context = %v", err)
	}

	// The built-in runs for anyone, and create_job schedules a script
	// without reaching the ordinary job handler (or a model).
	if out, isErr := call(w.member, "list_scripts", nil); isErr || !strings.Contains(out, "csv-summary") {
		t.Errorf("a member's list_scripts = %q", out)
	}
	if out, isErr := call(w.member, "run_script", map[string]any{"script": "csv-summary", "args": map[string]any{"bogus": 1}}); !isErr || !strings.Contains(out, "args") {
		t.Errorf("bad args over MCP = %q (error %v)", out, isErr)
	}
	out, isErr = call(w.member, "create_job", map[string]any{
		"description": "Nightly", "cron_expr": "0 3 * * *", "script": "csv-summary", "script_scope": "builtin",
		"script_args": map[string]any{"bogus": 1}, "output": map[string]any{"to": "card"},
	})
	if !isErr || !strings.Contains(out, "args") {
		t.Errorf("create_job with bad script args = %q (error %v)", out, isErr)
	}
	if out, isErr := call(w.member, "create_job", map[string]any{
		"description": "Nightly", "cron_expr": "0 3 * * *", "script_id": id, "output": map[string]any{"to": "card"},
	}); !isErr {
		t.Errorf("a draft was scheduled over MCP: %q", out)
	}
}
