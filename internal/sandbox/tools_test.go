package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
)

var tokenRE = regexp.MustCompile(`kitreg_[0-9a-f]{64}`)

func TestRunnerTools(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()

	if text, err := k.svc.toolList(ctx, c); err != nil || !strings.Contains(text, "No sandbox runners yet") {
		t.Fatalf("empty list: %q, %v", text, err)
	}
	text, err := k.svc.toolCreateToken(ctx, c, json.RawMessage(`{"name":"office-1","max_sessions":3,"labels":["gpu"]}`))
	if err != nil {
		t.Fatal(err)
	}
	token := tokenRE.FindString(text)
	wantCmd := `curl -fsSL -o kit-runner "` + k.url + `/runner/kit-runner?arch=$(uname -m)" && chmod +x kit-runner && sudo ./kit-runner install --url ` + k.url + ` --token ` + token
	if token == "" || !strings.Contains(text, wantCmd) || !strings.Contains(text, "expires in one hour") {
		t.Fatalf("create token text:\n%s", text)
	}
	if err := tryRegister(k, token); err != nil {
		t.Fatalf("the token from the tool did not register a runner: %v", err)
	}
	if text, _ := k.svc.toolCreateToken(ctx, c, json.RawMessage(`{"name":"office-1"}`)); !strings.Contains(text, "already exists") {
		t.Errorf("duplicate name: %q", text)
	}
	if text, _ := k.svc.toolCreateToken(ctx, c, nil); tokenRE.FindString(text) == "" {
		t.Errorf("no arguments should generate a name: %q", text)
	}

	text, _ = k.svc.toolList(ctx, c)
	if !strings.Contains(text, "- office-1: offline") || !strings.Contains(text, ": pending, token expires") {
		t.Errorf("list:\n%s", text)
	}
	if strings.Contains(text, "kitreg_") {
		t.Error("the listing shows a registration token")
	}

	// In order: each step depends on what the one before left behind.
	for _, step := range [][2]string{
		{`{}`, "Pass runner"},
		{`{"runner":"nope"}`, "No runner named 'nope'"},
		{`{"runner":"office-1","scope":"all"}`, "not both"},
		{`{"scope":"registrations"}`, "Cancelled 1 unused registration"},
		{`{"runner":"office-1"}`, "Runner 'office-1' revoked"},
		{`{"scope":"all"}`, "Revoked 0 runner(s)"},
	} {
		if text, err := k.svc.toolRevoke(ctx, c, json.RawMessage(step[0])); err != nil || !strings.Contains(text, step[1]) {
			t.Errorf("revoke %s = %q, %v; want %q", step[0], text, err, step[1])
		}
	}
	if _, err := k.svc.toolRevoke(ctx, c, json.RawMessage(`{"scope":"everything"}`)); err == nil {
		t.Error("an unknown scope was accepted")
	}

	member := &services.Caller{TenantID: c.TenantID, UserID: c.UserID}
	if _, err := k.svc.toolCreateToken(ctx, member, nil); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("member created a token: %v", err)
	}
	if _, err := k.svc.toolList(ctx, member); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("member listed runners: %v", err)
	}
	if _, err := k.svc.toolRevoke(ctx, member, json.RawMessage(`{"scope":"all"}`)); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("member revoked runners: %v", err)
	}
}

// Both surfaces expose the same three admin tools, and the MCP handlers
// give the same answers as the shared Service methods the agent calls.
func TestRunnerToolsOnBothSurfaces(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	mcpTools := buildMCPTools(k.svc)
	if len(mcpTools) != len(runnerTools) || len(runnerTools) != 3 {
		t.Fatalf("%d MCP tools for %d metas", len(mcpTools), len(runnerTools))
	}
	call := func(name string, args map[string]any) string {
		t.Helper()
		for _, tool := range mcpTools {
			if tool.Tool.Name != name {
				continue
			}
			req := mcp.CallToolRequest{}
			req.Params.Name, req.Params.Arguments = name, args
			res, err := tool.Handler(auth.WithCaller(context.Background(), c), req)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return res.Content[0].(mcp.TextContent).Text
		}
		t.Fatalf("no MCP tool %s", name)
		return ""
	}
	for _, meta := range runnerTools {
		if !meta.AdminOnly {
			t.Errorf("%s is not admin-only", meta.Name)
		}
		if agentHandler(meta.Name, k.svc) == nil {
			t.Errorf("%s has no agent handler", meta.Name)
		}
	}
	created := call("create_runner_registration_token", map[string]any{"name": "via-mcp", "max_sessions": float64(4)})
	if tokenRE.FindString(created) == "" || !strings.Contains(created, "'via-mcp' (up to 4 sessions)") {
		t.Fatalf("MCP create:\n%s", created)
	}
	viaMCP := call("list_runners", nil)
	viaAgent, _ := k.svc.toolList(context.Background(), c)
	if viaMCP != viaAgent {
		t.Fatalf("surfaces disagree:\nMCP:   %s\nagent: %s", viaMCP, viaAgent)
	}
	if got := call("revoke_runner", map[string]any{"runner": "via-mcp"}); !strings.Contains(got, "Runner 'via-mcp' revoked") {
		t.Fatalf("MCP revoke: %s", got)
	}
	// No caller in context: refused, not run as anyone.
	res, err := mcpTools[0].Handler(context.Background(), mcp.CallToolRequest{})
	if err != nil || !res.IsError {
		t.Fatalf("unauthenticated MCP call: %+v, %v", res, err)
	}
}

func TestConsoleAPI(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	app := &App{pool: k.pool, svc: k.svc}
	do := func(h http.HandlerFunc, caller *services.Caller, body string, pathID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/x", bytes.NewBufferString(body))
		req.SetPathValue("id", pathID)
		req = req.WithContext(auth.WithCaller(req.Context(), caller))
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}

	rec := do(app.handleConsoleCreateToken, c, `{"name":"console-1","max_sessions":1}`, "")
	var created struct {
		Token, Name    string
		InstallCommand string `json:"install_command"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &created) != nil || !strings.Contains(created.InstallCommand, created.Token) || created.Name != "console-1" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := do(app.handleConsoleCreateToken, c, `{"name":"console-1"}`, ""); rec.Code != http.StatusConflict {
		t.Errorf("duplicate: %d", rec.Code)
	}
	if rec := do(app.handleConsoleCreateToken, c, `{"name":"Bad Name"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bad name: %d", rec.Code)
	}
	if err := tryRegister(k, created.Token); err != nil {
		t.Fatal(err)
	}

	rec = do(app.handleConsoleList, c, "", "")
	var list listJSON
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Runners) != 1 || !list.Enabled {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if list.Runners[0].State != "offline" || list.Runners[0].MaxSessions != 1 || strings.Contains(rec.Body.String(), "kitreg_") {
		t.Fatalf("list body: %s", rec.Body)
	}

	other := k.tenant()
	if rec := do(app.handleConsoleRevoke, other, "", list.Runners[0].ID); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant's admin revoking by id: %d", rec.Code)
	}
	member := &services.Caller{TenantID: c.TenantID, UserID: c.UserID}
	for name, h := range map[string]http.HandlerFunc{
		"list": app.handleConsoleList, "create": app.handleConsoleCreateToken,
		"revoke": app.handleConsoleRevoke, "revoke scope": app.handleConsoleRevokeScope,
	} {
		if rec := do(h, member, `{"scope":"all"}`, list.Runners[0].ID); rec.Code != http.StatusForbidden {
			t.Errorf("%s as a non-admin: %d", name, rec.Code)
		}
	}
	if rec := do(app.handleConsoleRevoke, c, "", list.Runners[0].ID); rec.Code != 200 {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	if rec := do(app.handleConsoleRevokeScope, c, `{"scope":"all"}`, ""); rec.Code != 200 {
		t.Errorf("revoke scope: %d %s", rec.Code, rec.Body)
	}
	if rec := do(app.handleConsoleRevokeScope, c, `{"scope":"bogus"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bogus scope: %d", rec.Code)
	}
}
