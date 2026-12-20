package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// A read tool of the kind save_to is for, standing in for Square's: it
// returns generated data, or with save_to sends it to the workspace.
const toolTestRead = "savetest_read"

type saveToTestApp struct{}

func init() { apps.Register(saveToTestApp{}) }

func (saveToTestApp) Name() string         { return "savetest" }
func (saveToTestApp) SystemPrompt() string { return "" }
func (saveToTestApp) ToolMetas() []services.ToolMeta {
	return []services.ToolMeta{{
		Name: toolTestRead, Effect: services.EffectRead, Description: "Test-only read tool.",
		Schema: services.Props(map[string]any{
			"shape":            services.Field("string", "array, object, csv or big"),
			services.SaveToArg: services.SaveToField(),
		}),
	}}
}
func (saveToTestApp) RegisterMCPTools(*pgxpool.Pool, *services.Services) []mcpserver.ServerTool {
	return nil
}
func (saveToTestApp) RegisterRoutes(apps.Mux) {}
func (saveToTestApp) RegisterAgentTools(_ context.Context, r any, _ *services.Caller, _ bool) {
	reg, ok := r.(*tools.Registry)
	if !ok {
		return
	}
	meta := saveToTestApp{}.ToolMetas()[0]
	reg.Register(tools.Def{Name: meta.Name, Description: meta.Description, Schema: meta.Schema, Handler: testReadHandler})
}

func testReadHandler(ec *tools.ExecContext, input json.RawMessage) (string, error) {
	var in struct {
		Shape  string `json:"shape"`
		SaveTo string `json:"save_to"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", err
	}
	data, format := []byte(`[{"sku":"A1","qty":3,"note":"SECRETROW-ONE"},{"sku":"B2","qty":5},{"sku":"C3","qty":7}]`), services.SaveFormatJSON
	switch in.Shape {
	case "object":
		data = []byte(`{"total":15,"currency":"USD","note":"SECRETROW-OBJ"}`)
	case "csv":
		data, format = []byte("sku,qty\nA1,3\nB2,5\n"), services.SaveFormatCSV
	case "big":
		data = []byte(strings.Repeat("x", overCapBytes))
	}
	if in.SaveTo != "" {
		return tools.SaveResult(ec, in.SaveTo, data, format)
	}
	return string(data), nil
}

// ScenarioSaveTo: a read tool's save_to puts the full result in the
// sandbox and answers with a summary only; bad paths, kept folders and an
// over-cap result are refused with nothing written.
func ScenarioSaveTo(t *testing.T, f SandboxFactory) {
	w := newWorld(t)
	w.start(f)
	a := w.agent("Data Saver", toolTestRead, toolReadFile)
	w.assign("Pull the numbers", a.UserID)
	read := func(shape, to string) anthropic.Response {
		return callTool(toolTestRead, map[string]any{"shape": shape, "save_to": to})
	}
	w.llm.script(
		read("array", "raw/rows.json"),
		read("object", "raw/totals.json"),
		read("csv", "raw/rows.csv"),
		read("array", "/etc/rows.json"),
		read("array", "../rows.json"),
		read("array", "keep/agent/rows.json"),
		read("big", "raw/big.json"),
		callTool(toolReadFile, map[string]any{"path": "raw/rows.json"}),
		callTool(toolFinishTaskRun, map[string]any{"summary": "done", "outcome": OutcomeDone}),
	)
	w.runDue()
	calls := w.llm.calls()
	if len(calls) != 9 {
		t.Fatalf("model calls = %d, want 9", len(calls))
	}
	result := func(i int) string { return lastToolResult(t, calls[i]) }
	for i, want := range map[int][]string{
		1: {"Saved to raw/rows.json", "JSON array, 3 rows", "columns: note, qty, sku"},
		2: {"Saved to raw/totals.json", "JSON object, 3 keys: currency, note, total"},
		3: {"Saved to raw/rows.csv", "CSV, 2 rows", "header: sku, qty"},
		4: {"relative to the workspace"},
		5: {"outside the sandbox"},
		6: {"under keep/"},
		7: {"over the", "nothing was saved"},
	} {
		got := result(i)
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Errorf("result %d lacks %q:\n%s", i, s, got)
			}
		}
		if strings.Contains(got, "SECRETROW") {
			t.Errorf("result %d carries the raw data:\n%s", i, got)
		}
	}
	// The file did land in the sandbox: read_file sees the whole thing.
	if got := result(8); !strings.Contains(got, "SECRETROW-ONE") || !strings.Contains(got, `"sku": "A1"`) && !strings.Contains(got, `"sku":"A1"`) {
		t.Errorf("read_file of the saved file = %s", got)
	}
	for i := 1; i <= 7; i++ {
		if strings.Contains(requestText(t, calls[i]), "SECRETROW-ONE") {
			t.Errorf("the raw data reached the model's context by call %d", i)
		}
	}
}

func TestSaveTo_RefusedOutsideASandboxRun(t *testing.T) {
	w := newWorld(t)
	ec := &tools.ExecContext{Ctx: w.ctx, Pool: w.pool, Tenant: w.tenant}
	if _, err := instance.saveToWorkspace(ec, "raw/x.json", []byte("[]")); err == nil || !strings.Contains(err.Error(), "inside an agent's run") {
		t.Errorf("saveToWorkspace outside a run = %v", err)
	}
	// With the real saver installed (agents app init), a call from no run
	// through the shared helper fails the same way and never panics.
	if _, err := tools.SaveResult(ec, "raw/x.json", []byte("[]"), services.SaveFormatJSON); err == nil {
		t.Error("SaveResult outside a run succeeded")
	}
	tools.SetWorkspaceSaver(nil)
	defer tools.SetWorkspaceSaver(instance.saveToWorkspace)
	if _, err := tools.SaveResult(ec, "raw/x.json", []byte("[]"), services.SaveFormatJSON); err == nil || !strings.Contains(err.Error(), "needs a sandbox run") {
		t.Errorf("SaveResult with no saver = %v", err)
	}
}

func TestSaveToPath(t *testing.T) {
	w := &workspace{layout: &layout{readOnlyRoles: map[string]bool{}}}
	for raw, ok := range map[string]bool{
		"raw/a.json": true, "tmp/a.csv": true, "a.json": true, "./raw/a.json": true,
		"": false, "/abs/a.json": false, "/workspace/raw/a.json": false, "../a.json": false, "raw/../../a": false,
		"raw/": false, ".": false, "keep/agent/a.json": false, "keep": false, "scripts/a.py": false, "keep/tenant/a": false,
	} {
		_, err := saveToPath(w, raw)
		if (err == nil) != ok {
			t.Errorf("saveToPath(%q) err = %v, want ok=%v", raw, err, ok)
		}
	}
	if got, _ := saveToPath(w, "./raw/a.json"); got != "raw/a.json" {
		t.Errorf("cleaned = %q", got)
	}
}

func TestSaveSummaryNeverCarriesTheData(t *testing.T) {
	got := services.SaveSummary("raw/x.json", []byte(`[{"a":"SECRET"}]`), services.SaveFormatJSON)
	if strings.Contains(got, "SECRET") || !strings.Contains(got, "Saved to raw/x.json") {
		t.Errorf("summary = %q", got)
	}
}
