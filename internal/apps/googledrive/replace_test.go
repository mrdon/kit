package googledrive

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

// gateSink stands in for the cards service: it records the card a gated
// call asked for.
type gateSink struct {
	cards []gateCard
}

type gateCard struct {
	id      uuid.UUID
	tool    string
	args    json.RawMessage
	preview tools.GateCardPreview
}

func (g *gateSink) CreateGateCard(_ context.Context, _ *tools.ExecContext, tool string, args json.RawMessage, p tools.GateCardPreview) (uuid.UUID, string, error) {
	c := gateCard{id: uuid.New(), tool: tool, args: args, preview: p}
	g.cards = append(g.cards, c)
	return c.id, "", nil
}

func newGateSink(t *testing.T) *gateSink {
	t.Helper()
	g := &gateSink{}
	tools.SetGateCreator(g)
	t.Cleanup(func() { tools.SetGateCreator(nil) })
	return g
}

// agentCall is the agent calling drive_replace in its run: the registry
// gates it and files a card.
func (w *world) agentCall(input string) (tools.ExecResult, error) {
	ctx := context.Background()
	reg := tools.NewRegistry(ctx, w.caller(w.tenant, w.agent), true)
	return reg.ExecuteWithResult(w.ec(ctx, w.agent), toolReplace, json.RawMessage(input))
}

// approve replays a card's call the way ResolveDecision does: as the
// approving admin, with the approval token on ctx.
func (w *world) approve(card gateCard, resolve uuid.UUID) (tools.ExecResult, error) {
	ctx := approval.WithToken(context.Background(), approval.Mint(card.id, resolve))
	reg := tools.NewRegistry(ctx, w.caller(w.tenant, w.admin), false)
	return reg.ExecuteWithResult(w.ec(ctx, w.admin), card.tool, card.args)
}

func TestReplace_FilesACardAndUploadsOnlyAfterApproval(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new-and-longer")

	res, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Halted || !strings.Contains(res.Output, "requires human approval") {
		t.Fatalf("call was not gated: %+v", res)
	}
	if w.fake.uploadCount() != 0 {
		t.Fatal("uploaded before approval")
	}
	if len(gates.cards) != 1 {
		t.Fatalf("%d cards", len(gates.cards))
	}
	card := gates.cards[0]
	if card.tool != toolReplace || card.preview.Title != `Replace "report.pdf" in Google Drive?` {
		t.Errorf("card = %s %q", card.tool, card.preview.Title)
	}
	for _, s := range []string{"report.pdf", `**Folder:** "2027"`, "modified in Drive:** " + oldTime, "8 B", `"out/report.pdf" (19 B)`} {
		if !strings.Contains(card.preview.Body, s) {
			t.Errorf("card body lacks %q:\n%s", s, card.preview.Body)
		}
	}
	// The card carries what to show; the bytes are staged, not in the card.
	if strings.Contains(string(card.args), "new-and-longer") {
		t.Errorf("card args carry the file: %s", card.args)
	}

	// The workspace changes after the card: the approved bytes still win.
	sb.files["out/report.pdf"] = []byte("CHANGED AFTER THE CARD")
	resolve := uuid.New()
	out, err := w.approve(card, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Output, `Replaced "report.pdf" (id REP)`) {
		t.Errorf("result = %q", out.Output)
	}
	if w.fake.uploadCount() != 1 {
		t.Fatalf("%d uploads", w.fake.uploadCount())
	}
	up := w.fake.uploads[0]
	if up.ID != "REP" || string(up.Body) != "%PDF-new-and-longer" || up.ContentType != mimePDF {
		t.Errorf("upload = %+v", up)
	}
	if !strings.HasSuffix(up.Auth, "/auth/drive") { // the write scope, only here
		t.Errorf("upload used %q", up.Auth)
	}
	if f := w.fake.files["REP"]; f.Name != "report.pdf" || f.Parent != "Y27" {
		t.Errorf("file identity changed: %+v", f)
	}

	// The same approval retried uploads nothing and answers the same.
	again, err := w.approve(card, resolve)
	if err != nil || again.Output != out.Output || w.fake.uploadCount() != 1 {
		t.Errorf("retry: %v %q uploads=%d", err, again.Output, w.fake.uploadCount())
	}
	// A different approval of the same card (it went back to pending while
	// the upload finished late) gets the same answer and uploads nothing.
	if late, err := w.approve(card, uuid.New()); err != nil || late.Output != out.Output || w.fake.uploadCount() != 1 {
		t.Errorf("second approval = %v %q uploads=%d", err, late.Output, w.fake.uploadCount())
	}
	// The staged bytes are gone once used.
	var n int
	_ = w.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_drive_replace_stages WHERE tenant_id = $1 AND data IS NOT NULL", w.tenant.ID).Scan(&n)
	if n != 0 {
		t.Errorf("%d stages still hold bytes", n)
	}
}

func TestReplace_RefusalsFileNoCard(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	sb.files["out/empty.pdf"] = []byte{}
	sb.files["out/book.xlsx"] = []byte("xlsx")
	sb.files["out/huge.pdf"] = make([]byte, maxFileBytes+1)
	sb.files["out/report.bin"] = []byte("x")
	sb.files["out/report"] = []byte("x")
	w.fake.add(&dfile{ID: "ODD", Name: "odd.bin", Mime: "application/octet-stream", Parent: "Y27", Data: []byte("x")})
	for _, c := range []struct{ name, input, want string }{
		{"missing workspace file", `{"file_id":"REP","source_path":"out/nope.pdf"}`, "could not read out/nope.pdf"},
		{"over the cap", `{"file_id":"REP","source_path":"out/huge.pdf"}`, "over the cap"},
		{"empty file", `{"file_id":"REP","source_path":"out/empty.pdf"}`, "is empty"},
		{"a pdf over a sheet", `{"file_id":"SHEET","source_path":"out/report.pdf"}`, "replaced from an .xlsx file"},
		{"unknown extension", `{"file_id":"REP","source_path":"out/report.bin"}`, "no file extension Kit knows"},
		{"no extension", `{"file_id":"REP","source_path":"out/report"}`, "no file extension Kit knows"},
		{"unknown target type", `{"file_id":"ODD","source_path":"out/report.pdf"}`, "can't match to an upload"},
		{"a folder", `{"file_id":"Y27","source_path":"out/report.pdf"}`, "is a folder"},
		{"wrong kind", `{"file_id":"REP","source_path":"out/book.xlsx"}`, "same kind of file"},
		{"unknown file", `{"file_id":"NOPE","source_path":"out/report.pdf"}`, "share the file or its folder with"},
		{"no source", `{"file_id":"REP"}`, "both required"},
	} {
		res, err := w.agentCall(c.input)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if res.Halted || !strings.Contains(res.Output, c.want) {
			t.Errorf("%s: halted=%v %q, want %q", c.name, res.Halted, res.Output, c.want)
		}
	}
	if len(gates.cards) != 0 || w.fake.uploadCount() != 0 {
		t.Errorf("refusals made %d cards and %d uploads", len(gates.cards), w.fake.uploadCount())
	}
}

func TestReplace_OutsideASandboxIsRefused(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	gates := newGateSink(t) // no workspace reader installed
	ctx := context.Background()
	reg := tools.NewRegistry(ctx, w.caller(w.tenant, w.admin), false)
	res, err := reg.ExecuteWithResult(w.ec(ctx, w.admin), toolReplace, json.RawMessage(`{"file_id":"REP","source_path":"out/report.pdf"}`))
	if err != nil || res.Halted || !strings.Contains(res.Output, "needs a sandbox run") {
		t.Errorf("outside a sandbox: %v %+v", err, res)
	}
	if len(gates.cards) != 0 || w.fake.uploadCount() != 0 {
		t.Error("a card or upload without a sandbox")
	}
}

func TestReplace_ChangedFileAndForgedApprovalsUploadNothing(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	card := gates.cards[0]

	// A token for some other card, with this card's arguments.
	forged := card
	forged.id = uuid.New()
	if _, err := w.approve(forged, uuid.New()); err == nil || !strings.Contains(err.Error(), "no staged upload belongs to this approval") {
		t.Errorf("forged card = %v", err)
	}
	// Without any token the registry gates the call again instead of running it.
	ctx := context.Background()
	reg := tools.NewRegistry(ctx, w.caller(w.tenant, w.admin), false)
	again, _ := reg.ExecuteWithResult(w.ec(ctx, w.admin), card.tool, card.args)
	if !again.Halted || w.fake.uploadCount() != 0 {
		t.Errorf("no token: halted=%v uploads=%d", again.Halted, w.fake.uploadCount())
	}
	// Someone edits the file in Drive before the card is approved.
	w.fake.touch("REP")
	if _, err := w.approve(card, uuid.New()); err == nil || !strings.Contains(err.Error(), "changed in Drive after this card was made") {
		t.Errorf("changed file = %v", err)
	}
	if w.fake.uploadCount() != 0 {
		t.Error("uploaded over a changed file")
	}
}

func TestReplace_TenantIsolation(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	card := gates.cards[0]

	// Another workspace, connected to the same Google, replays the card.
	other := w.newTenant()
	w.connect(other)
	otherAdmin := w.newUser(other, "other-admin", false, models.RoleAdmin)
	ctx := approval.WithToken(context.Background(), approval.Mint(card.id, uuid.New()))
	reg := tools.NewRegistry(ctx, w.caller(other, otherAdmin), false)
	ec := &tools.ExecContext{Ctx: ctx, Pool: w.pool, Tenant: other, User: otherAdmin}
	if _, err := reg.ExecuteWithResult(ec, card.tool, card.args); err == nil || !strings.Contains(err.Error(), "no staged upload belongs to this approval") {
		t.Errorf("another tenant's replay = %v", err)
	}
	if w.fake.uploadCount() != 0 {
		t.Error("another workspace uploaded")
	}
	// A workspace that never connected Google cannot stage one either.
	bare := w.newTenant()
	bareAdmin := w.newUser(bare, "bare-admin", false, models.RoleAdmin)
	rctx := context.Background()
	breg := tools.NewRegistry(rctx, w.caller(bare, bareAdmin), false)
	res, _ := breg.ExecuteWithResult(&tools.ExecContext{Ctx: rctx, Pool: w.pool, Tenant: bare, User: bareAdmin}, toolReplace,
		json.RawMessage(`{"file_id":"REP","source_path":"out/report.pdf"}`))
	if res.Halted || !strings.Contains(res.Output, "Google isn't connected") {
		t.Errorf("not connected: %+v", res)
	}
}
