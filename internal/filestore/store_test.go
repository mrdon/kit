package filestore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

func newTenant(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	teamID := "T_files_" + uuid.NewString()
	tenant, err := models.UpsertTenant(context.Background(), pool, teamID, "files-test", "enc-placeholder",
		models.SanitizeSlug("files-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID)
	})
	return tenant.ID
}

func count(t *testing.T, pool *pgxpool.Pool, table string, tenantID uuid.UUID) int {
	t.Helper()
	var n int
	// table is one of three literals below, never input.
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*) FROM "+table+" WHERE tenant_id = $1", tenantID).Scan(&n); err != nil {
		t.Fatalf("counting %s: %v", table, err)
	}
	return n
}

func mustWrite(t *testing.T, s *Store, tenantID uuid.UUID, sc Scope, path, content string) *WriteResult {
	t.Helper()
	res, err := s.Write(context.Background(), WriteInput{TenantID: tenantID, Scope: sc, Path: path, Data: []byte(content)})
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return res
}

// Two tenants store the same bytes at the same path in the "same" scope
// id. Each gets its own blob and its own file, and neither can reach the
// other's by id, path, hash or version, on any of the three tables.
func TestTenantIsolationOnEveryTable(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	a, b := newTenant(t, pool), newTenant(t, pool)
	shared := uuid.New() // the same scope id in both tenants
	sc := Scope{Kind: ScopeAgent, ID: shared}

	fa := mustWrite(t, s, a, sc, "leads.csv", "same bytes").File
	mustWrite(t, s, a, sc, "leads.csv", "a's second version")
	fb := mustWrite(t, s, b, sc, "leads.csv", "same bytes").File
	sum := Hash([]byte("same bytes"))

	// file_blobs: one row each for the shared bytes; a's second version
	// is invisible to b.
	if got := count(t, pool, "file_blobs", b); got != 1 {
		t.Errorf("tenant b blobs = %d, want 1", got)
	}
	if _, err := s.Read(ctx, b, Hash([]byte("a's second version"))); !errors.Is(err, ErrBlobNotFound) {
		t.Errorf("tenant b read tenant a's blob by hash: %v", err)
	}
	if data, err := s.Read(ctx, b, sum); err != nil || string(data) != "same bytes" {
		t.Errorf("tenant b reading its own blob: %q, %v", data, err)
	}

	// files: by id, by path, in a listing, and for every mutation.
	if _, err := s.GetByID(ctx, b, fa.ID); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("tenant b loaded tenant a's file by id: %v", err)
	}
	if got, err := s.Get(ctx, b, sc, "leads.csv"); err != nil || got.ID != fb.ID {
		t.Errorf("tenant b's file by path = %v, %v; want its own", got, err)
	}
	if list, err := s.List(ctx, b, []Scope{sc}); err != nil || len(list) != 1 || list[0].ID != fb.ID {
		t.Errorf("tenant b's listing = %v, %v", list, err)
	}
	if err := s.SetNote(ctx, b, fa.ID, "hijacked", nil); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("tenant b set a note on tenant a's file: %v", err)
	}
	if err := s.Delete(ctx, b, fa.ID, nil); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("tenant b deleted tenant a's file: %v", err)
	}
	if again, err := s.GetByID(ctx, a, fa.ID); err != nil || again.Note != "" || again.DeletedAt != nil {
		t.Errorf("tenant a's file was touched: %+v, %v", again, err)
	}

	// file_versions: history and single versions.
	if hist, err := s.History(ctx, b, fa.ID); err != nil || len(hist) != 0 {
		t.Errorf("tenant b read tenant a's history: %v, %v", hist, err)
	}
	histA, err := s.History(ctx, a, fa.ID)
	if err != nil || len(histA) != 2 {
		t.Fatalf("tenant a's history = %v, %v; want 2 versions", histA, err)
	}
	if _, err := s.GetVersion(ctx, b, fa.ID, histA[0].ID); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("tenant b loaded tenant a's version: %v", err)
	}
	if n, _, err := s.ScopeUsage(ctx, b, sc); err != nil || n != int64(len("same bytes")) {
		t.Errorf("tenant b's usage = %d, %v; want only its own bytes", n, err)
	}

	// Pruning one tenant leaves the other alone.
	if _, err := s.Prune(ctx, b, time.Now().Add(400*24*time.Hour)); err != nil {
		t.Fatalf("pruning b: %v", err)
	}
	if got := count(t, pool, "file_versions", a); got != 2 {
		t.Errorf("pruning tenant b removed tenant a's versions: %d left", got)
	}
}

// The same bytes stored twice in a tenant are one blob, whatever the
// scope or path; in another tenant they are a separate blob.
func TestBlobsDedupeWithinATenantOnly(t *testing.T) {
	pool := testdb.Open(t)
	s := New(pool)
	a, b := newTenant(t, pool), newTenant(t, pool)
	agent, role := Scope{Kind: ScopeAgent, ID: uuid.New()}, Scope{Kind: ScopeRole, ID: uuid.New()}

	mustWrite(t, s, a, agent, "one.txt", "identical")
	mustWrite(t, s, a, agent, "two.txt", "identical")
	mustWrite(t, s, a, role, "three.txt", "identical")
	if got := count(t, pool, "file_blobs", a); got != 1 {
		t.Errorf("tenant a blobs = %d, want 1 for three files with the same bytes", got)
	}
	if got := count(t, pool, "file_versions", a); got != 3 {
		t.Errorf("tenant a versions = %d, want 3", got)
	}
	if got := count(t, pool, "file_blobs", b); got != 0 {
		t.Errorf("tenant b blobs = %d before it stored anything", got)
	}
	mustWrite(t, s, b, agent, "one.txt", "identical")
	if got := count(t, pool, "file_blobs", b); got != 1 {
		t.Errorf("tenant b blobs = %d, want its own copy", got)
	}
	var total int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM file_blobs WHERE sha256 = $1 AND tenant_id = ANY($2)`,
		Hash([]byte("identical")), []uuid.UUID{a, b}).Scan(&total); err != nil || total != 2 {
		t.Errorf("rows for that hash across both tenants = %d (%v), want 2", total, err)
	}
}

func TestVersionsHistorySoftDeleteAndRevive(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeRole, ID: uuid.New()}

	first := mustWrite(t, s, tenant, sc, "plan.md", "v1")
	if !first.Created || first.Unchanged {
		t.Fatalf("first write = %+v, want created", first)
	}
	if same := mustWrite(t, s, tenant, sc, "plan.md", "v1"); !same.Unchanged || same.Created {
		t.Errorf("writing the same bytes = %+v, want unchanged and no new version", same)
	}
	second := mustWrite(t, s, tenant, sc, "plan.md", "v2")
	if second.Created || second.File.ID != first.File.ID {
		t.Errorf("second write = %+v, want a new version of the same file", second)
	}
	hist, err := s.History(ctx, tenant, first.File.ID)
	if err != nil || len(hist) != 2 {
		t.Fatalf("history = %v, %v; want 2 versions", hist, err)
	}
	if hist[0].ID != *second.File.CurrentVersionID || hist[1].SHA256 != Hash([]byte("v1")) {
		t.Errorf("history should be newest first: %+v", hist)
	}
	if old, err := s.Read(ctx, tenant, hist[1].SHA256); err != nil || string(old) != "v1" {
		t.Errorf("an old version must stay readable: %q, %v", old, err)
	}

	if err := s.Delete(ctx, tenant, first.File.ID, nil); err != nil {
		t.Fatalf("deleting: %v", err)
	}
	if _, err := s.Get(ctx, tenant, sc, "plan.md"); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("a deleted file is still found by path: %v", err)
	}
	if list, _ := s.List(ctx, tenant, []Scope{sc}); len(list) != 0 {
		t.Errorf("a deleted file is still listed: %v", list)
	}
	if gone, err := s.GetByID(ctx, tenant, first.File.ID); err != nil || gone.DeletedAt == nil {
		t.Errorf("soft delete should keep the row: %+v, %v", gone, err)
	}
	if hist, _ := s.History(ctx, tenant, first.File.ID); len(hist) != 2 {
		t.Errorf("a deleted file keeps its history, got %d versions", len(hist))
	}
	revived := mustWrite(t, s, tenant, sc, "plan.md", "v3")
	if !revived.Created || revived.File.ID != first.File.ID {
		t.Errorf("writing a deleted path = %+v, want the same file revived", revived)
	}
	if hist, _ := s.History(ctx, tenant, first.File.ID); len(hist) != 3 {
		t.Errorf("a revived file keeps its history, got %d versions", len(hist))
	}
}

func TestWriteBaseCheckSendsTheLoserBeside(t *testing.T) {
	pool := testdb.Open(t)
	s := New(pool)
	ctx := context.Background()
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeAgent, ID: uuid.New()}
	base := mustWrite(t, s, tenant, sc, "x.csv", "v1").File.CurrentVersionID
	mustWrite(t, s, tenant, sc, "x.csv", "v2 by someone else")

	save := func(data string, baseID *uuid.UUID) *WriteResult {
		res, err := s.Write(ctx, WriteInput{
			TenantID: tenant, Scope: sc, Path: "x.csv", Data: []byte(data),
			CheckBase: true, BaseVersionID: baseID, ConflictSuffix: ".conflict-abc",
		})
		if err != nil {
			t.Fatalf("saving: %v", err)
		}
		return res
	}
	lost := save("v2 by the run", base)
	if !lost.Conflict || lost.File.Path != "x.csv.conflict-abc" {
		t.Fatalf("stale save = %+v (%s), want it beside the file", lost, lost.File.Path)
	}
	if cur, _ := s.Get(ctx, tenant, sc, "x.csv"); cur == nil || cur.SHA256 != Hash([]byte("v2 by someone else")) {
		t.Errorf("the file itself must be untouched: %+v", cur)
	}
	if same := save("v2 by someone else", base); same.Conflict || !same.Unchanged {
		t.Errorf("a stale save of identical bytes is not a conflict: %+v", same)
	}
	// "There was no file" is a base too: a file that appeared meanwhile conflicts.
	if fresh := save("new file", nil); !fresh.Conflict {
		t.Errorf("saving a new file over one that appeared meanwhile = %+v, want a conflict", fresh)
	}
	cur, _ := s.Get(ctx, tenant, sc, "x.csv")
	if ok := save("v3", cur.CurrentVersionID); ok.Conflict || ok.File.Path != "x.csv" {
		t.Errorf("a save from the current version = %+v, want it in place", ok)
	}
}

// Many savers racing to create one path end with one live file.
func TestConcurrentCreatesMakeOneFile(t *testing.T) {
	pool := testdb.Open(t)
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeAgent, ID: uuid.New()}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			_, err := s.Write(context.Background(), WriteInput{
				TenantID: tenant, Scope: sc, Path: "race.txt", Data: fmt.Appendf(nil, "writer %d", i),
			})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a racing write failed: %v", err)
		}
	}
	if got := count(t, pool, "files", tenant); got != 1 {
		t.Errorf("files = %d, want 1", got)
	}
	if got := count(t, pool, "file_versions", tenant); got != 8 {
		t.Errorf("versions = %d, want 8", got)
	}
}

func TestPrune(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeAgent, ID: uuid.New()}
	now := time.Now()
	age := func(table, col string, id any, d time.Duration) {
		t.Helper()
		// table and col are literals below.
		if _, err := pool.Exec(ctx, "UPDATE "+table+" SET "+col+" = $3 WHERE tenant_id = $1 AND "+idCol(table)+" = $2",
			tenant, id, now.Add(-d)); err != nil {
			t.Fatalf("ageing %s: %v", table, err)
		}
	}
	old := 100 * 24 * time.Hour

	// stale.txt: an old version, superseded. Its blob goes with it.
	stale := mustWrite(t, s, tenant, sc, "stale.txt", "old bytes").File
	mustWrite(t, s, tenant, sc, "stale.txt", "new bytes")
	// quiet.txt: one version, old but current. It stays for ever.
	quiet := mustWrite(t, s, tenant, sc, "quiet.txt", "untouched for months").File
	// recent.txt: a superseded version inside the window stays.
	mustWrite(t, s, tenant, sc, "recent.txt", "r1")
	mustWrite(t, s, tenant, sc, "recent.txt", "r2")
	// gone.txt: deleted long ago; the whole file goes.
	gone := mustWrite(t, s, tenant, sc, "gone.txt", "deleted long ago").File
	if err := s.Delete(ctx, tenant, gone.ID, nil); err != nil {
		t.Fatalf("deleting: %v", err)
	}
	// An orphan blob from a save that failed half way, a week old, and
	// one from a save in flight right now.
	blobs := NewPostgresBlobstore(pool)
	orphan, _ := blobs.Put(ctx, tenant, []byte("orphan"))
	inFlight, _ := blobs.Put(ctx, tenant, []byte("in flight"))

	// Retention runs from when a version was replaced.
	age("file_versions", "superseded_at", *stale.CurrentVersionID, old)
	age("file_versions", "created_at", *stale.CurrentVersionID, old)
	age("file_versions", "created_at", *quiet.CurrentVersionID, old)
	age("files", "deleted_at", gone.ID, old)
	for _, content := range []string{"old bytes", "untouched for months", "deleted long ago", "orphan"} {
		age("file_blobs", "created_at", Hash([]byte(content)), old)
	}

	res, err := s.Prune(ctx, tenant, now)
	if err != nil {
		t.Fatalf("pruning: %v", err)
	}
	if res.Versions != 1 || res.Files != 1 || res.Blobs != 3 {
		t.Errorf("pruned %+v; want 1 version (stale), 1 file (gone), 3 blobs (stale's, gone's, the orphan)", res)
	}
	for content, want := range map[string]bool{
		"old bytes": false, "new bytes": true, "untouched for months": true,
		"r1": true, "r2": true, "deleted long ago": false,
	} {
		_, err := s.Read(ctx, tenant, Hash([]byte(content)))
		if (err == nil) != want {
			t.Errorf("blob %q present = %v, want %v (%v)", content, err == nil, want, err)
		}
	}
	if _, err := s.Read(ctx, tenant, orphan); !errors.Is(err, ErrBlobNotFound) {
		t.Errorf("the old orphan blob should be gone: %v", err)
	}
	if _, err := s.Read(ctx, tenant, inFlight); err != nil {
		t.Errorf("a blob stored a moment ago must survive (its version may not be written yet): %v", err)
	}
	if _, err := s.GetByID(ctx, tenant, gone.ID); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("a file deleted 100 days ago should be gone: %v", err)
	}
	if again, err := s.Prune(ctx, tenant, now); err != nil || again.Versions+again.Files+again.Blobs != 0 {
		t.Errorf("a second pass = %+v, %v; want nothing left to do", again, err)
	}
}

func idCol(table string) string {
	if table == "file_blobs" {
		return "sha256"
	}
	return "id"
}

func TestCleanPath(t *testing.T) {
	for in, want := range map[string]string{
		"x.csv": "x.csv", "a/b/c.txt": "a/b/c.txt", "caf\u00e9/menu.md": "caf\u00e9/menu.md",
	} {
		if got, err := CleanPath(in); err != nil || got != want {
			t.Errorf("CleanPath(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{
		"", "/etc/passwd", "../x", "a/../b", "a/./b", "a//b", "a/", `a\b`, "a\x00b", "a\nb",
		"bad\xffname", strings.Repeat("x", 600), ".", "..",
	} {
		if got, err := CleanPath(bad); err == nil {
			t.Errorf("CleanPath(%q) accepted it as %q", bad, got)
		}
	}
}
