package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

func TestRunnerTools(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()

	if text, err := k.svc.toolList(ctx, c); err != nil || !strings.Contains(text, "No sandbox runners yet") {
		t.Fatalf("empty list: %q, %v", text, err)
	}
	// add_runner hands out the console page, never a token.
	tenant, err := models.GetTenantByID(ctx, k.pool, c.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	text, err := k.svc.toolAddRunner(ctx, c)
	if err != nil || !strings.Contains(text, k.url+"/"+tenant.Slug+"/web/admin/runners") {
		t.Fatalf("add_runner: %q, %v", text, err)
	}
	if strings.Contains(text, "kitreg_") {
		t.Fatalf("add_runner put a token in a tool result:\n%s", text)
	}
	if rows, _ := k.svc.List(ctx, c); len(rows) != 0 {
		t.Fatalf("add_runner created %d runner(s); it must mint nothing", len(rows))
	}
	// The console is where tokens come from.
	reg, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "office-1", MaxSessions: 3})
	if err != nil {
		t.Fatal(err)
	}
	wantCmd := `curl -fsSL -o kit-runner "` + k.url + `/runner/kit-runner?arch=$(uname -m)" && chmod +x kit-runner && printf %s '` +
		reg.Token + `' | sudo ./kit-runner install --url ` + k.url + ` --token-file -`
	if got := InstallCommand(k.url, reg.Token); got != wantCmd {
		t.Fatalf("install command:\n%s\nwant:\n%s", got, wantCmd)
	}
	if err := tryRegister(k, reg.Token); err != nil {
		t.Fatalf("the console's token did not register a runner: %v", err)
	}
	if _, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{}); err != nil {
		t.Fatalf("no name should generate one: %v", err)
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
	if _, err := k.svc.toolAddRunner(ctx, member); !errors.Is(err, services.ErrForbidden) {
		t.Errorf("member used add_runner: %v", err)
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
	// No tool on either surface can mint or reveal a registration token:
	// a tool result is stored in the transcript and session_events.
	for _, meta := range runnerTools {
		if strings.Contains(meta.Name, "token") {
			t.Errorf("tool %s deals in tokens", meta.Name)
		}
	}
	added := call("add_runner", nil)
	viaAgentAdd, _ := k.svc.toolAddRunner(context.Background(), c)
	if added != viaAgentAdd || !strings.Contains(added, "/web/admin/runners") || strings.Contains(added, "kitreg_") {
		t.Fatalf("MCP add_runner:\n%s\nagent:\n%s", added, viaAgentAdd)
	}
	if _, err := k.svc.CreateRegistrationToken(context.Background(), c, NewRunner{Name: "via-mcp", MaxSessions: 4}); err != nil {
		t.Fatal(err)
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
