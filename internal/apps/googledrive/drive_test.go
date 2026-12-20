package googledrive

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

func (w *world) seedFolders() {
	w.fake.add(&dfile{ID: "FIN", Name: "Finance", Mime: folderMime, Parent: "ROOT"})
	w.fake.add(&dfile{ID: "Y27", Name: "2027", Mime: folderMime, Parent: "FIN"})
	w.fake.add(&dfile{ID: "DIST", Name: "distribution.xlsx", Mime: mimeXLSX, Parent: "Y27", Data: []byte("xlsx-bytes")})
	w.fake.add(&dfile{ID: "REP", Name: "report.pdf", Mime: mimePDF, Parent: "Y27", Data: []byte("%PDF-old")})
	w.fake.add(&dfile{ID: "SHEET", Name: "Brew plan", Mime: mimeSheet, Parent: "Y27",
		Exports: map[string][]byte{exportMimes[exportXLSX]: []byte("sheet-xlsx"), exportMimes[exportCSV]: []byte("a,b\n1,2\n")}})
	w.fake.add(&dfile{ID: "DOC", Name: "Checklist", Mime: mimeDoc, Parent: "Y27",
		Exports: map[string][]byte{exportMimes[exportPDF]: []byte("doc-pdf"), exportMimes[exportDOCX]: []byte("doc-docx")}})
}

func TestList_ByIDByPathNameAndPaging(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	ctx := context.Background()
	admin := w.caller(w.tenant, w.admin)

	out, err := w.app.ListFolder(ctx, admin, ListInput{FolderID: "Y27"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"distribution.xlsx" | id=DIST`, mimeXLSX, "report.pdf", "Brew plan", "modified " + oldTime, "10 B"} {
		if !strings.Contains(out, s) {
			t.Errorf("listing lacks %q:\n%s", s, out)
		}
	}
	// A path under the configured root, and the root itself.
	byPath, err := w.app.ListFolder(ctx, admin, ListInput{Path: "Finance/2027"})
	if err != nil || !strings.Contains(byPath, "id=DIST") {
		t.Errorf("by path: %v\n%s", err, byPath)
	}
	root, err := w.app.ListFolder(ctx, admin, ListInput{})
	if err != nil || !strings.Contains(root, `"Finance" | id=FIN | folder`) {
		t.Errorf("root: %v\n%s", err, root)
	}
	if _, err := w.app.ListFolder(ctx, admin, ListInput{Path: "Finance/Nope"}); err == nil || !strings.Contains(err.Error(), `no folder named "Nope"`) {
		t.Errorf("bad path = %v", err)
	}
	named, _ := w.app.ListFolder(ctx, admin, ListInput{FolderID: "Y27", NameContains: "report"})
	if !strings.Contains(named, "report.pdf") || strings.Contains(named, "distribution") {
		t.Errorf("name filter:\n%s", named)
	}
	// Paging: one at a time, the token leads to the rest.
	first, _ := w.app.ListFolder(ctx, admin, ListInput{FolderID: "Y27", Limit: 2})
	tok := strings.TrimSpace(first[strings.Index(first, "page_token=")+len("page_token="):])
	tok = strings.Fields(tok)[0]
	if tok == "" || strings.Count(first, " | id=") != 2 {
		t.Fatalf("first page:\n%s", first)
	}
	second, _ := w.app.ListFolder(ctx, admin, ListInput{FolderID: "Y27", Limit: 2, PageToken: tok})
	if strings.Count(second, " | id=") != 2 {
		t.Errorf("second page:\n%s", second)
	}
	// Capped at 200 whatever is asked.
	if _, err := w.app.ListFolder(ctx, admin, ListInput{FolderID: "Y27", Limit: 5000}); err != nil {
		t.Fatal(err)
	}
	if got := w.fake.pageSz[len(w.fake.pageSz)-1]; got != maxListLimit {
		t.Errorf("page size = %d, want %d", got, maxListLimit)
	}
	// Listing asks for the read-only scope, never the write one.
	for _, s := range w.fake.scopes {
		if !strings.HasSuffix(s, "/drive.readonly") {
			t.Errorf("list minted scope %q", s)
		}
	}
}

func TestDownload_BinarySavedToWorkspace(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	input, _ := json.Marshal(map[string]any{"file_id": "DIST", "save_to": "raw/distribution.xlsx"})
	out, err := handleDownload(w.app)(w.ec(context.Background(), w.admin), input)
	if err != nil {
		t.Fatal(err)
	}
	if string(sb.saved["raw/distribution.xlsx"]) != "xlsx-bytes" {
		t.Errorf("saved %q", sb.saved)
	}
	if !strings.Contains(out, "Saved to raw/distribution.xlsx") || strings.Contains(out, "xlsx-bytes") {
		t.Errorf("reply = %q", out)
	}
	// save_to is required; the bytes never come back in the reply.
	noSave, _ := handleDownload(w.app)(w.ec(context.Background(), w.admin), json.RawMessage(`{"file_id":"DIST"}`))
	if !strings.Contains(noSave, "save_to is required") {
		t.Errorf("no save_to: %q", noSave)
	}
}

func TestDownload_ExportsSheetsAndDocs(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	run := func(id, as string) (string, error) {
		in, _ := json.Marshal(map[string]any{"file_id": id, "export_as": as, "save_to": "raw/" + id})
		return handleDownload(w.app)(w.ec(context.Background(), w.admin), in)
	}
	if _, err := run("SHEET", ""); err != nil || string(sb.saved["raw/SHEET"]) != "sheet-xlsx" {
		t.Errorf("sheet default: %v %q", err, sb.saved["raw/SHEET"])
	}
	if _, err := run("SHEET", "csv"); err != nil || string(sb.saved["raw/SHEET"]) != "a,b\n1,2\n" {
		t.Errorf("sheet csv: %v %q", err, sb.saved["raw/SHEET"])
	}
	if _, err := run("DOC", ""); err != nil || string(sb.saved["raw/DOC"]) != "doc-pdf" {
		t.Errorf("doc default: %v %q", err, sb.saved["raw/DOC"])
	}
	if _, err := run("DOC", "docx"); err != nil || string(sb.saved["raw/DOC"]) != "doc-docx" {
		t.Errorf("doc docx: %v %q", err, sb.saved["raw/DOC"])
	}
	for _, c := range []struct{ id, as, want string }{
		{"DOC", "xlsx", "can be exported as"},
		{"DIST", "pdf", "export_as doesn't apply"},
		{"Y27", "", "is a folder"},
		{"MISSING", "", "share the file or its folder with kit@proj.iam.gserviceaccount.com"},
	} {
		out, _ := run(c.id, c.as)
		if !strings.Contains(out, c.want) {
			t.Errorf("%s as %q: %q, want %q", c.id, c.as, out, c.want)
		}
	}
}

func TestDownload_SizeCapAndNoSandbox(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	w.fake.add(&dfile{ID: "BIG", Name: "huge.bin", Mime: "application/octet-stream", Parent: "Y27", Data: []byte("x"), SizeOverride: maxFileBytes + 1})
	in := json.RawMessage(`{"file_id":"BIG","save_to":"raw/huge.bin"}`)
	out, _ := handleDownload(w.app)(w.ec(context.Background(), w.admin), in)
	if !strings.Contains(out, "over the 25 MB cap") || len(sb.saved) != 0 {
		t.Errorf("over cap: %q saved=%d", out, len(sb.saved))
	}
	// No sandbox: the call fails and nothing is downloaded into thin air.
	tools.SetWorkspaceSaver(nil)
	if _, err := handleDownload(w.app)(w.ec(context.Background(), w.admin), json.RawMessage(`{"file_id":"DIST","save_to":"raw/d.xlsx"}`)); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Errorf("no sandbox = %v", err)
	}
}

func TestNotConnectedAndTenantIsolation(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	other := w.newTenant() // no Google integration
	otherAdmin := w.newUser(other, "other-admin", false, "admin")
	ctx := context.Background()
	if _, err := w.app.ListFolder(ctx, w.caller(other, otherAdmin), ListInput{FolderID: "Y27"}); err == nil || !strings.Contains(err.Error(), "Google isn't connected") {
		t.Errorf("not connected = %v", err)
	}
	if _, err := w.app.FetchFile(ctx, w.caller(other, otherAdmin), "DIST", ""); err == nil || !strings.Contains(err.Error(), "Google isn't connected") {
		t.Errorf("not connected download = %v", err)
	}
	if n := len(w.fake.auths); n != 0 {
		t.Errorf("the unconnected workspace reached Drive %d times", n)
	}
}

func TestPermissions_PeopleAdminsAgentsGrant(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	ctx := context.Background()
	if _, err := w.app.ListFolder(ctx, w.caller(w.tenant, w.member), ListInput{FolderID: "Y27"}); err == nil {
		t.Error("a plain member listed Drive")
	}
	if _, err := w.app.ListFolder(ctx, w.caller(w.tenant, w.agent), ListInput{FolderID: "Y27"}); err != nil {
		t.Errorf("agent: %v", err)
	}
	has := func(c *services.Caller, restrict ...string) map[string]bool {
		reg := tools.NewRegistry(ctx, c, true)
		if len(restrict) > 0 {
			reg.RestrictToTools(restrict)
		}
		got := map[string]bool{}
		for _, d := range reg.DefinitionsFor(c) {
			got[d.Name] = true
		}
		return got
	}
	for _, name := range []string{toolList, toolDownload, toolReplace} {
		if has(w.caller(w.tenant, w.member))[name] {
			t.Errorf("a member sees %s", name)
		}
		if !has(w.caller(w.tenant, w.admin))[name] {
			t.Errorf("an admin does not see %s", name)
		}
		if !has(w.caller(w.tenant, w.agent), name, "load_skill")[name] {
			t.Errorf("a granted agent does not see %s", name)
		}
		if has(w.caller(w.tenant, w.agent), "load_skill")[name] {
			t.Errorf("an ungranted agent sees %s", name)
		}
	}
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestMCP_ListWorksWorkspaceToolsRefuse(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	handlers := map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){}
	for _, tl := range buildDriveMCPTools(w.app) {
		handlers[tl.Tool.Name] = tl.Handler
	}
	ctx := auth.WithCaller(context.Background(), w.caller(w.tenant, w.admin))
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"folder_id": "Y27"}
	res, err := handlers[toolList](ctx, req)
	if err != nil || res.IsError || !strings.Contains(text(res), "id=DIST") {
		t.Fatalf("mcp list: %v %v", err, res)
	}
	agentOut, _ := handleList(w.app)(w.ec(context.Background(), w.admin), json.RawMessage(`{"folder_id":"Y27"}`))
	if agentOut != text(res) {
		t.Errorf("surfaces differ:\nmcp: %s\nagent: %s", text(res), agentOut)
	}
	req.Params.Arguments = map[string]any{"file_id": "DIST", "save_to": "raw/x", "source_path": "x"}
	for _, name := range []string{toolDownload, toolReplace} {
		res, _ = handlers[name](ctx, req)
		if !res.IsError || !strings.Contains(text(res), "only works inside a Kit agent's sandbox run") {
			t.Errorf("%s over MCP: %v %q", name, res.IsError, text(res))
		}
	}
	if w.fake.uploadCount() != 0 {
		t.Error("an MCP call uploaded")
	}
	// A plain member is refused on MCP too.
	member := auth.WithCaller(context.Background(), w.caller(w.tenant, w.member))
	req.Params.Arguments = map[string]any{"folder_id": "Y27"}
	if res, _ = handlers[toolList](member, req); !res.IsError {
		t.Error("a member listed Drive over MCP")
	}
}

// The agent and MCP surfaces take identical schemas.
func TestSchemasIdenticalOnBothSurfaces(t *testing.T) {
	w := newWorld(t)
	reg := tools.NewRegistry(context.Background(), w.caller(w.tenant, w.admin), false)
	mcpTools := map[string]map[string]any{}
	for _, tl := range buildDriveMCPTools(w.app) {
		var s map[string]any
		_ = json.Unmarshal(tl.Tool.RawInputSchema, &s)
		mcpTools[tl.Tool.Name] = s
	}
	for _, meta := range driveTools {
		want, _ := json.Marshal(meta.Schema)
		got, _ := json.Marshal(mcpTools[meta.Name])
		if string(want) != string(got) {
			t.Errorf("%s MCP schema differs:\n%s\n%s", meta.Name, want, got)
		}
		var agentProps map[string]any
		found := false
		for _, d := range reg.DefinitionsFor(w.caller(w.tenant, w.admin)) {
			if d.Name == meta.Name {
				found = true
				raw, _ := json.Marshal(d.InputSchema)
				var sc map[string]any
				_ = json.Unmarshal(raw, &sc)
				agentProps, _ = sc["properties"].(map[string]any)
			}
		}
		if !found {
			t.Fatalf("no agent tool %s", meta.Name)
		}
		props, _ := meta.Schema["properties"].(map[string]any)
		for k := range props {
			if agentProps[k] == nil {
				t.Errorf("%s agent schema lacks %s", meta.Name, k)
			}
		}
	}
}
