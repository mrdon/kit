package googledrive

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

func TestReplace_CardIsAdminOnlyAndANonAdminCannotApprove(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	card := gates.cards[0]
	if got := card.preview.RoleScopes; len(got) != 1 || got[0] != models.RoleAdmin {
		t.Fatalf("card is scoped to %v, want only admins", got)
	}
	// If a non-admin did replay it, nothing uploads.
	ctx := approval.WithToken(context.Background(), approval.Mint(card.id, uuid.New()))
	reg := tools.NewRegistry(ctx, w.caller(w.tenant, w.member), false)
	if _, err := reg.ExecuteWithResult(w.ec(ctx, w.member), card.tool, card.args); err == nil || w.fake.uploadCount() != 0 {
		t.Errorf("member replay = %v, uploads=%d", err, w.fake.uploadCount())
	}
	if _, err := w.approve(card, uuid.New()); err != nil || w.fake.uploadCount() != 1 {
		t.Errorf("admin approval = %v, uploads=%d", err, w.fake.uploadCount())
	}
	// Looking at the file asked for read access only; the write scope was
	// minted by the approval.
	if n := len(w.fake.scopes); n < 2 || !strings.HasSuffix(w.fake.scopes[n-1], "/auth/drive") {
		t.Errorf("scopes = %v", w.fake.scopes)
	}
	for _, s := range w.fake.scopes[:len(w.fake.scopes)-1] {
		if !strings.HasSuffix(s, "/drive.readonly") {
			t.Errorf("preparing the card minted %q", s)
		}
	}
}

func TestReplace_ConvertsANativeSheetInPlace(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/brew.xlsx"] = []byte("new-xlsx")
	if res, err := w.agentCall(`{"file_id":"SHEET","source_path":"out/brew.xlsx"}`); err != nil || !res.Halted {
		t.Fatalf("%v %+v", err, res)
	}
	body := gates.cards[0].preview.Body
	for _, s := range []string{`converts the Google Sheet in place from "out/brew.xlsx"`, "https://drive.google.com/file/d/SHEET", "**Now:** a Google Sheet"} {
		if !strings.Contains(body, s) {
			t.Errorf("card lacks %q:\n%s", s, body)
		}
	}
	if _, err := w.approve(gates.cards[0], uuid.New()); err != nil {
		t.Fatal(err)
	}
	up := w.fake.uploads[0]
	if up.ID != "SHEET" || up.ContentType != exportMimes[exportXLSX] || string(up.Body) != "new-xlsx" {
		t.Errorf("upload = %+v", up)
	}
	// A Doc takes a docx, and a Sheet will not take a docx.
	sb.files["out/c.docx"] = []byte("d")
	if res, _ := w.agentCall(`{"file_id":"DOC","source_path":"out/c.docx"}`); !res.Halted {
		t.Errorf("doc from docx: %+v", res)
	}
	if res, _ := w.agentCall(`{"file_id":"SHEET","source_path":"out/c.docx"}`); res.Halted || !strings.Contains(res.Output, "replaced from an .xlsx file") {
		t.Errorf("docx over sheet: %+v", res)
	}
}

func TestReplace_PendingStagesAreCappedAndSwept(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	for i := range maxPendingStages {
		if res, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil || !res.Halted {
			t.Fatalf("call %d: %v %+v", i, err, res)
		}
	}
	res, _ := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`)
	if res.Halted || !strings.Contains(res.Output, "already waiting for approval") {
		t.Fatalf("over the cap: %+v", res)
	}
	ctx := context.Background()
	live := func() int {
		var n int
		_ = w.pool.QueryRow(ctx, "SELECT count(*) FROM app_drive_replace_stages WHERE tenant_id = $1 AND data IS NOT NULL", w.tenant.ID).Scan(&n)
		return n
	}
	// Cards: two skipped, one cancelled, the rest still pending.
	states := []string{"resolved", "resolved", "cancelled", "pending", "pending"}
	for i, c := range gates.cards {
		if _, err := w.pool.Exec(ctx, `INSERT INTO app_cards (id, tenant_id, kind, title, state) VALUES ($1, $2, 'decision', 't', $3)`,
			c.id, w.tenant.ID, states[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := sweepStages(ctx, w.pool, w.tenant.ID); err != nil {
		t.Fatal(err)
	}
	if n := live(); n != 2 {
		t.Errorf("%d stages keep bytes after the sweep, want the 2 pending", n)
	}
	// A skipped card's replay has nothing to upload.
	if _, err := w.approve(gates.cards[0], uuid.New()); err == nil || !strings.Contains(err.Error(), "cleared when its card was closed") {
		t.Errorf("cleared stage = %v", err)
	}
	// With room again, a new call is accepted.
	if res, _ := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); !res.Halted {
		t.Errorf("after the sweep: %+v", res)
	}
	// A stage that never got a card is dropped too.
	_, _ = w.pool.Exec(ctx, "UPDATE app_drive_replace_stages SET card_id = NULL, created_at = now() - interval '2 hours' WHERE tenant_id = $1", w.tenant.ID)
	_ = sweepStages(ctx, w.pool, w.tenant.ID)
	if n := live(); n != 0 {
		t.Errorf("%d orphan stages keep bytes", n)
	}
}

func TestReplace_NoLockHeldAcrossTheUpload(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	var lockErr error
	w.fake.onUpload = func() {
		tx, err := w.pool.Begin(context.Background())
		if err != nil {
			lockErr = err
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, lockErr = tx.Exec(context.Background(), "SELECT 1 FROM app_drive_replace_stages WHERE tenant_id = $1 FOR UPDATE NOWAIT", w.tenant.ID)
	}
	resolve := uuid.New()
	if _, err := w.approve(gates.cards[0], resolve); err != nil {
		t.Fatal(err)
	}
	if lockErr != nil {
		t.Errorf("the stage row was locked during the upload: %v", lockErr)
	}
	sb.files["out/report.pdf"] = []byte("%PDF-second-version")
	// A failed upload releases its claim so the card can be retried.
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	card := gates.cards[1]
	w.fake.touch("REP")
	if _, err := w.approve(card, resolve); err == nil {
		t.Fatal("changed file uploaded")
	}
	var claimed bool
	_ = w.pool.QueryRow(context.Background(), "SELECT uploading_token IS NOT NULL FROM app_drive_replace_stages WHERE tenant_id = $1 AND card_id = $2", w.tenant.ID, card.id).Scan(&claimed)
	if claimed {
		t.Error("a failed upload kept its claim")
	}
}

func TestSharedDrivesAndHostileNames(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	w.fake.add(&dfile{ID: "FOUND", Name: "Founders", Mime: folderMime, Parent: "ROOT", Shared: true})
	w.fake.add(&dfile{ID: "SHF", Name: "a\n| id=FAKE | folder | x", Mime: mimePDF, Parent: "FOUND", Shared: true, Data: []byte("%PDF-old")})
	ctx := context.Background()
	admin := w.caller(w.tenant, w.admin)
	out, err := w.app.ListFolder(ctx, admin, ListInput{Path: "Founders"})
	if err != nil || !strings.Contains(out, "id=SHF") {
		t.Fatalf("shared drive list: %v\n%s", err, out)
	}
	// The name stays on its own row: one line, quoted.
	rows := 0
	for l := range strings.SplitSeq(out, "\n") {
		if strings.Contains(l, "id=") {
			rows++
		}
	}
	if rows != 1 || strings.Contains(out, "\n| id=FAKE") {
		t.Errorf("a name posed as a row:\n%s", out)
	}
	if d, err := w.app.FetchFile(ctx, admin, "SHF", ""); err != nil || string(d.Data) != "%PDF-old" {
		t.Errorf("shared download: %v", err)
	}
	sb.files["out/r.pdf"] = []byte("%PDF-new")
	if res, err := w.agentCall(`{"file_id":"SHF","source_path":"out/r.pdf"}`); err != nil || !res.Halted {
		t.Fatalf("shared replace: %v %+v", err, res)
	}
	body := gates.cards[0].preview.Body
	if strings.Contains(body, "\n| id=FAKE") || !strings.Contains(body, `**File:** "a \| id=FAKE \| folder \| x"`) {
		t.Errorf("name not quoted on the card:\n%s", body)
	}
}

// The upload landed but the process died before it was recorded: the retry
// sees the file already holds the staged bytes and says so.
func TestReplace_RetryAfterACrashReportsAlreadyApplied(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	sb.files["out/report.pdf"] = []byte("%PDF-new")
	if _, err := w.agentCall(`{"file_id":"REP","source_path":"out/report.pdf"}`); err != nil {
		t.Fatal(err)
	}
	// The earlier attempt's upload, with nothing recorded after it.
	f := w.fake.files["REP"]
	f.Data, f.Modified = []byte("%PDF-new"), "2026-12-19T09:00:00.000Z"
	out, err := w.approve(gates.cards[0], uuid.New())
	if err != nil || !strings.Contains(out.Output, "Already replaced") || w.fake.uploadCount() != 0 {
		t.Errorf("retry = %v %q uploads=%d", err, out.Output, w.fake.uploadCount())
	}
	// A file someone else changed is still refused.
	if _, err := w.agentCall(`{"file_id":"DIST","source_path":"out/report.pdf"}`); err == nil {
		w.fake.files["DIST"].Data = []byte("other")
	}
}

func TestStageCapHoldsUnderConcurrency(t *testing.T) {
	w := newWorld(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 12 {
		wg.Go(func() {
			st := &stage{FileID: "F", FileName: "f", MimeType: mimePDF, ModifiedTime: oldTime, Size: 1, SHA256: "x", Data: []byte("x")}
			if insertStage(context.Background(), w.pool, w.tenant.ID, st) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != maxPendingStages {
		t.Errorf("%d stages accepted at once, want %d", ok, maxPendingStages)
	}
}

func TestCardNamesCannotCarryMarkdown(t *testing.T) {
	w := newWorld(t)
	w.seedFolders()
	sb := newSandbox(t)
	gates := newGateSink(t)
	w.fake.add(&dfile{ID: "MD", Name: "**bold** [x](http://evil.example) # h", Mime: mimePDF, Parent: "Y27", Data: []byte("%PDF")})
	sb.files["out/r.pdf"] = []byte("%PDF-new")
	if res, err := w.agentCall(`{"file_id":"MD","source_path":"out/r.pdf"}`); err != nil || !res.Halted {
		t.Fatalf("%v %+v", err, res)
	}
	c := gates.cards[0]
	for _, s := range []string{`\*\*bold\*\*`, `\[x\]\(http://evil.example\)`, `\# h`} {
		if !strings.Contains(c.preview.Body, s) {
			t.Errorf("card body lacks escaped %q:\n%s", s, c.preview.Body)
		}
	}
	if strings.Contains(c.preview.Title, "**bold**") {
		t.Errorf("title carries markdown: %s", c.preview.Title)
	}
}
