package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/filestore"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

type fileWorld struct {
	t             *testing.T
	ctx           context.Context
	pool          *pgxpool.Pool
	tenantID      uuid.UUID
	svc           *services.Services
	admin, member *services.Caller
}

func newFileWorld(t *testing.T) *fileWorld {
	t.Helper()
	pool := testdb.Open(t)
	ctx := context.Background()
	teamID := "T_mcpfiles_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, teamID, "mcp-files", "enc-placeholder",
		models.SanitizeSlug("mcpfiles-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	w := &fileWorld{t: t, ctx: ctx, pool: pool, tenantID: tenant.ID, svc: services.New(pool, nil, "", nil)}
	w.admin, w.member = w.person("Ada", true), w.person("Mo", false)
	return w
}

func (w *fileWorld) person(name string, admin bool) *services.Caller {
	w.t.Helper()
	u, err := models.GetOrCreateUser(w.ctx, w.pool, w.tenantID, "U"+uuid.NewString()[:8], name, "UTC")
	if err != nil {
		w.t.Fatalf("creating user: %v", err)
	}
	return &services.Caller{Kind: services.CallerUser, TenantID: w.tenantID, UserID: u.ID, IsAdmin: admin}
}

func (w *fileWorld) call(c *services.Caller, name string, args map[string]any) (string, bool) {
	w.t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := fileMCPHandler(name, w.pool, w.svc)(auth.WithCaller(w.ctx, c), req)
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	return resultText(res), res.IsError
}

func resultText(res *mcp.CallToolResult) string {
	var text strings.Builder
	for _, part := range res.Content {
		if tc, ok := part.(mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String()
}

type recordingGate struct{ cards []string }

func (g *recordingGate) CreateGateCardForCaller(_ context.Context, _ *services.Caller, toolName string, args json.RawMessage, _ tools.GateCardPreview) (uuid.UUID, string, error) {
	g.cards = append(g.cards, toolName+" "+string(args))
	return uuid.New(), "", nil
}

// purge_kept_file never runs from an MCP call: the call makes a decision
// card and stops. The operation itself refuses any context that does not
// carry an approval, whoever calls it.
func TestPurgeIsGatedOnEverySurface(t *testing.T) {
	w := newFileWorld(t)
	gate := &recordingGate{}
	old := currentGateCreator
	SetGateCreator(gate)
	t.Cleanup(func() { SetGateCreator(old) })

	if out, isErr := w.call(w.admin, "put_kept_file", map[string]any{"scope": "tenant", "path": "big.csv", "content": "v1"}); isErr {
		t.Fatal(out)
	}
	w.call(w.admin, "put_kept_file", map[string]any{"scope": "tenant", "path": "big.csv", "content": "v2"})
	ref := services.FileRef{Scope: "tenant", Path: "big.csv"}
	args := map[string]any{"scope": "tenant", "path": "big.csv"}
	purge := alwaysGatedMCP(services.PurgeFileTool.Name, true, tools.GateCardPreview{})
	mcpPurge := func(c *services.Caller) (string, bool) {
		var req mcp.CallToolRequest
		req.Params.Name = services.PurgeFileTool.Name
		req.Params.Arguments = args
		res, err := purge(auth.WithCaller(w.ctx, c), req)
		if err != nil {
			t.Fatal(err)
		}
		return resultText(res), res.IsError
	}
	if out, isErr := mcpPurge(w.member); !isErr || len(gate.cards) != 0 {
		t.Fatalf("a member's purge = %q (error %v), cards %v; want refused with no card", out, isErr, gate.cards)
	}
	out, isErr := mcpPurge(w.admin)
	if isErr || !strings.HasPrefix(out, tools.HaltedPrefix) || len(gate.cards) != 1 {
		t.Fatalf("an admin's purge over MCP = %q (error %v), cards %v; want HALTED and one card", out, isErr, gate.cards)
	}
	files := w.svc.Files
	actor := func(c *services.Caller) services.FileActor { return files.ActorFor(w.ctx, c, nil) }
	if _, _, err := files.GetRange(w.ctx, actor(w.admin), ref, "", 0, 100); err != nil {
		t.Fatalf("the file was purged without approval: %v", err)
	}

	// The service method, reached directly: no approval, no purge.
	if _, err := files.Purge(w.ctx, actor(w.admin), ref, false); !errors.Is(err, services.ErrNeedsApproval) {
		t.Fatalf("Purge with no approval on the context = %v, want ErrNeedsApproval", err)
	}
	approved := w.approvedPurge(true)
	// A card some caller wrote (not built by the gate) approves nothing.
	if _, err := files.Purge(w.approvedPurge(false), actor(w.admin), ref, false); !errors.Is(err, services.ErrNeedsApproval) {
		t.Fatalf("a purge approved by a card the gate did not build = %v, want ErrNeedsApproval", err)
	}
	if _, err := files.Purge(approved, actor(w.member), ref, false); !errors.Is(err, services.ErrForbidden) {
		t.Fatalf("an approved purge by a non-admin = %v, want forbidden", err)
	}
	if out, err := files.Purge(approved, actor(w.admin), ref, true); err != nil || !strings.Contains(out, "1 old version") {
		t.Fatalf("approved history purge = %q, %v", out, err)
	}
	if out, err := files.Purge(approved, actor(w.admin), ref, false); err != nil || !strings.Contains(out, "gone for good") {
		t.Fatalf("approved purge = %q, %v", out, err)
	}
	if _, _, err := files.GetRange(w.ctx, actor(w.admin), ref, "", 0, 100); !errors.Is(err, services.ErrNotFound) {
		t.Fatalf("the file is still there after an approved purge: %v", err)
	}
}

// get_kept_file reads the part it shows, and can go on from an offset;
// list_kept_files pages.
func TestGetReadsARangeAndListPages(t *testing.T) {
	w := newFileWorld(t)
	var body strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&body, "row %05d\n", i)
	}
	content := body.String() // 200 KB
	if out, isErr := w.call(w.admin, "put_kept_file", map[string]any{"scope": "tenant", "path": "rows.txt", "content": content}); isErr {
		t.Fatal(out)
	}
	ref := map[string]any{"scope": "tenant", "path": "rows.txt"}
	first, isErr := w.call(w.member, "get_kept_file", ref)
	if isErr || !strings.Contains(first, "row 00000\n") || strings.Contains(first, "row 19999") || !strings.Contains(first, "offset") {
		t.Fatalf("first read: error %v, %d bytes; want the start of the file and how to read on", isErr, len(first))
	}
	rest, isErr := w.call(w.member, "get_kept_file", map[string]any{"scope": "tenant", "path": "rows.txt", "offset": 190000})
	if isErr || !strings.Contains(rest, "row 19999\n") || strings.Contains(rest, "row 00000") {
		t.Fatalf("read from an offset: error %v, %q...", isErr, rest[:min(len(rest), 200)])
	}
	// The service reads the range from the database, not the whole blob.
	_, chunk, err := w.svc.Files.GetRange(w.ctx, w.svc.Files.ActorFor(w.ctx, w.member, nil), services.FileRef{Scope: "tenant", Path: "rows.txt"}, "", 10, 9)
	if err != nil || string(chunk.Data) != "row 00001" {
		t.Fatalf("GetRange = %+v, %v", chunk, err)
	}

	for i := range 7 {
		w.call(w.admin, "put_kept_file", map[string]any{"scope": "tenant", "path": fmt.Sprintf("p/%d.txt", i), "content": "x"})
	}
	page1, _ := w.call(w.member, "list_kept_files", map[string]any{"limit": 3})
	page2, _ := w.call(w.member, "list_kept_files", map[string]any{"limit": 3, "offset": 3})
	if strings.Count(page1, ".txt") != 3 || !strings.Contains(page1, "offset 3") {
		t.Errorf("page 1 = %q; want three files and where the next page starts", page1)
	}
	if strings.Count(page2, ".txt") != 3 || page1 == page2 {
		t.Errorf("page 2 = %q; want the next three", page2)
	}
	all, _ := w.call(w.member, "list_kept_files", nil)
	if strings.Count(all, ".txt") != 8 {
		t.Errorf("an unpaged list of 8 files shows %d", strings.Count(all, ".txt"))
	}
}

// The secret check catches keys, in files and in notes, and leaves
// ordinary content alone: the first version refused any text with
// "EAAA" or "sk-" in the wrong place, binary files included.
func TestSecretCheckIsPreciseAndCoversNotes(t *testing.T) {
	w := newFileWorld(t)
	put := func(path, content, note string, b64 bool) (string, bool) {
		args := map[string]any{"scope": "tenant", "path": path, "content": content}
		if note != "" {
			args["note"] = note
		}
		if b64 {
			args["encoding"] = "base64"
		}
		return w.call(w.admin, "put_kept_file", args)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), []byte("EAAAl"+strings.Repeat("Qk9", 30)+" sk-ant-api03-"+strings.Repeat("A", 40))...)
	for name, content := range map[string]string{
		"slugs.md":   "see task-sk-1234 and the risk-assessment-for-the-new-desk-layout-and-seating-plan doc",
		"words.txt":  "AAAAEAAAAAEAAAABAAAA is base64 padding, not a key; ask-me-anything-about-kitchen-prep-schedules",
		"slack.md":   "post in xoxb-channel if unsure",
		"recipe.csv": "sku,name\nsk-001,Stout\nsk-002,Porter\n",
	} {
		if out, isErr := put(name, content, "", false); isErr {
			t.Errorf("%s was refused as a secret: %s", name, out)
		}
	}
	if out, isErr := put("logo.png", base64.StdEncoding.EncodeToString(png), "", true); isErr {
		t.Errorf("a binary file was scanned for secrets and refused: %s", out)
	}
	for name, content := range map[string]string{
		"anthropic.md": "key: sk-ant-api03-" + strings.Repeat("aB3_", 12),
		"openai.md":    "OPENAI=sk-proj-" + strings.Repeat("xY7z", 14),
		"square.txt":   "token EAAA" + strings.Repeat("q9Zx", 15),
		"slack.txt":    "xoxb-123456789012-123456789012-" + strings.Repeat("aB3d", 6),
		"key.pem":      "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----",
	} {
		if out, isErr := put(name, content, "", false); !isErr || !strings.Contains(out, "vault") {
			t.Errorf("%s was saved with a key in it: %q", name, out)
		}
	}
	if out, isErr := put("ok.md", "nothing secret", "token is sk-ant-api03-"+strings.Repeat("aB3_", 12), false); !isErr || !strings.Contains(out, "vault") {
		t.Errorf("a key in a note was saved: %q", out)
	}
}

// Old versions and deleted files are charged to their scope; a write
// that needs the room drops the oldest history, and a scope full of
// current files says how to free space.
func TestQuotaChargesHistoryToItsScope(t *testing.T) {
	w := newFileWorld(t)
	files := w.svc.Files
	files.Limits.ScopeBytes = 3000
	files.Limits.MaxFileBytes = 2000
	actor := files.ActorFor(w.ctx, w.admin, nil)
	put := func(path, content string) error {
		_, err := files.Put(w.ctx, actor, services.FileRef{Scope: "tenant", Path: path}, []byte(content), nil)
		return err
	}
	kb := func(c string) string { return strings.Repeat(c, 1000) }
	for _, c := range []string{"a", "b", "c"} {
		if err := put("report.txt", kb(c)); err != nil {
			t.Fatalf("version %s: %v", c, err)
		}
	}
	// Three versions fill the scope. A fourth fits only because the
	// oldest history is dropped for it; the current version and the one
	// before it are never the ones to go.
	if err := put("report.txt", kb("d")); err != nil {
		t.Fatalf("a write that needed old history's room was refused: %v", err)
	}
	store := filestore.New(w.pool)
	f, err := store.Get(w.ctx, w.tenantID, filestore.Scope{Kind: filestore.ScopeTenant, ID: w.tenantID}, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := store.History(w.ctx, w.tenantID, f.ID)
	if len(h) != 3 || h[0].SHA256 != filestore.Hash([]byte(kb("d"))) || h[1].SHA256 != filestore.Hash([]byte(kb("c"))) {
		t.Fatalf("history after trimming has %d versions; want d, c and one older", len(h))
	}
	// A second file still fits, at the cost of the last droppable
	// version; a third does not, and the refusal says what to do.
	if err := put("other.txt", kb("z")); err != nil {
		t.Fatalf("old history did not give way to a new file: %v", err)
	}
	if h, _ := store.History(w.ctx, w.tenantID, f.ID); len(h) != 2 {
		t.Fatalf("history has %d versions; the current one and the one before it must both survive trimming", len(h))
	}
	err = put("third.txt", kb("y"))
	if !errors.Is(err, services.ErrFileQuota) || !strings.Contains(err.Error(), "purge_kept_file") {
		t.Fatalf("a write into a full scope = %v; want a quota refusal that names purge_kept_file", err)
	}
	// Deleting does not hand the space back: the deleted file and its
	// history are still charged, until they are pruned or purged.
	if _, err := files.Delete(w.ctx, actor, services.FileRef{Scope: "tenant", Path: "report.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := put("third.txt", kb("y")); !errors.Is(err, services.ErrFileQuota) {
		t.Fatalf("a deleted file stopped counting against its scope: %v", err)
	}
	approved := w.approvedPurge(true)
	if _, err := files.Purge(approved, actor, services.FileRef{FileID: f.ID.String()}, false); err != nil {
		t.Fatalf("purging the deleted file: %v", err)
	}
	if err := put("third.txt", kb("y")); err != nil {
		t.Fatalf("purge did not free the space: %v", err)
	}
}

// Deleting a role does not leave its files in a scope nobody can list.
func TestDeletingARoleDeletesItsKeptFiles(t *testing.T) {
	w := newFileWorld(t)
	role, err := models.GetOrCreateRole(w.ctx, w.pool, w.tenantID, "popup", "popup")
	if err != nil {
		t.Fatal(err)
	}
	files := w.svc.Files
	res, err := files.Put(w.ctx, files.ActorFor(w.ctx, w.admin, nil), services.FileRef{Scope: "role", Role: "popup", Path: "plan.md"}, []byte("plan"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.svc.Roles.Delete(w.ctx, w.admin, "popup", true); err != nil {
		t.Fatalf("deleting the role: %v", err)
	}
	store := filestore.New(w.pool)
	if _, err := store.Get(w.ctx, w.tenantID, filestore.Scope{Kind: filestore.ScopeRole, ID: role.ID}, "plan.md"); !errors.Is(err, filestore.ErrFileNotFound) {
		t.Fatalf("the deleted role's file is still live: %v", err)
	}
	f, err := store.GetByID(w.ctx, w.tenantID, res.File.ID)
	if err != nil || f.DeletedAt == nil {
		t.Fatalf("the file should be soft-deleted, recoverable by id: %+v, %v", f, err)
	}
}

// approvedPurge is a context carrying the approval of a purge_kept_file card,
// as cards.ResolveDecision leaves it. builtByGate says whether the registry's
// gate built the card (the only kind that counts) or a caller wrote it.
func (w *fileWorld) approvedPurge(builtByGate bool) context.Context {
	w.t.Helper()
	cardID, token := uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO app_cards (id, tenant_id, kind, title, state) VALUES ($1, $2, 'decision', 'Purge?', 'resolving')`, []any{cardID, w.tenantID}},
		{`INSERT INTO app_card_decisions (card_id, tenant_id, is_gate_artifact, built_by_gate, resolved_option_id, resolve_token)
		  VALUES ($1, $2, true, $4, 'approve', $3)`, []any{cardID, w.tenantID, token, builtByGate}},
		{`INSERT INTO app_card_decision_options (card_id, tenant_id, option_id, sort_order, label, tool_name)
		  VALUES ($1, $2, 'approve', 0, 'Purge', $3)`, []any{cardID, w.tenantID, services.PurgeFileTool.Name}},
	} {
		if _, err := w.pool.Exec(w.ctx, q.sql, q.args...); err != nil {
			w.t.Fatalf("writing the approved card: %v", err)
		}
	}
	return approval.WithToken(w.ctx, approval.Mint(cardID, token))
}
