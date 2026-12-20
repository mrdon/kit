package filestore

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/testdb"
)

// "x" and "x/y" are two rows but cannot be two files on a disk, and kept
// files are copied onto one for every run. The store refuses the second,
// whichever comes first.
func TestWrite_RefusesAFileThatIsAlsoAFolder(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeRole, ID: uuid.New()}
	write := func(sc Scope, path string) error {
		_, err := s.Write(ctx, WriteInput{TenantID: tenant, Scope: sc, Path: path, Data: []byte(path)})
		return err
	}
	mustWrite(t, s, tenant, sc, "reports", "a file")
	mustWrite(t, s, tenant, sc, "data/2025/q1.csv", "a file in folders")
	for _, path := range []string{"reports/q1.csv", "reports/a/b", "data", "data/2025"} {
		if err := write(sc, path); !errors.Is(err, ErrPathClash) {
			t.Errorf("writing %q beside reports and data/2025/q1.csv: %v, want ErrPathClash", path, err)
		}
	}
	for _, path := range []string{"reports2", "report", "data/2025/q2.csv", "data/2026/q1.csv", "data2/x"} {
		if err := write(sc, path); err != nil {
			t.Errorf("%q clashes with nothing, but: %v", path, err)
		}
	}
	// Another scope is another folder; a deleted file blocks nothing; and
	// a new version of an existing file is never a clash.
	if err := write(Scope{Kind: ScopeRole, ID: uuid.New()}, "reports/q1.csv"); err != nil {
		t.Errorf("a clash was found across scopes: %v", err)
	}
	mustWrite(t, s, tenant, sc, "reports", "a new version")
	f, _ := s.Get(ctx, tenant, sc, "reports")
	if err := s.Delete(ctx, tenant, f.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := write(sc, "reports/q1.csv"); err != nil {
		t.Errorf("a deleted file still blocks its path as a folder: %v", err)
	}

	// Two saves racing to create "race" and "race/x": exactly one wins.
	for round := range 5 {
		rsc := Scope{Kind: ScopeAgent, ID: uuid.New()}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, path := range []string{"race", "race/x"} {
			wg.Go(func() { errs[i] = write(rsc, path) })
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("round %d: racing x and x/y gave %v and %v; want exactly one refused", round, errs[0], errs[1])
		}
	}
}

// A conflict copy's name is always one the store can hold and a tool can
// name, however long the path was.
func TestConflictPath(t *testing.T) {
	const suffix = ".conflict-12345678"
	long := strings.Repeat("a", 220) + "/" + strings.Repeat("b", 255)
	for _, path := range []string{
		"x.csv", "a/b/c.txt", long,
		strings.Repeat("d", 200) + "/" + strings.Repeat("é", 120), // multi-byte, cut on a boundary
		strings.Repeat("a/", 239) + "f",                           // 479 bytes of folders
	} {
		got, err := ConflictPath(path, suffix)
		if err != nil {
			t.Errorf("ConflictPath(%d bytes): %v", len(path), err)
			continue
		}
		if clean, err := CleanPath(got); err != nil || clean != got {
			t.Errorf("conflict path for a %d byte path is not storable: %v", len(path), err)
		}
		if !strings.HasSuffix(got, suffix) || got[:strings.LastIndexByte(got, '/')+1] != path[:strings.LastIndexByte(path, '/')+1] {
			t.Errorf("conflict path %q is not beside %q", got, path)
		}
	}
	if _, err := ConflictPath("x", "/evil"); err == nil {
		t.Error("a suffix with a slash was accepted")
	}

	// End to end, at the length cap: the reviewer's probe got a 273-byte
	// name the store then could not address.
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeTenant, ID: tenant}
	mustWrite(t, s, tenant, sc, long, "one")
	res, err := s.Write(ctx, WriteInput{TenantID: tenant, Scope: sc, Path: long, Data: []byte("two"), CheckBase: true, ConflictSuffix: suffix})
	if err != nil || !res.Conflict {
		t.Fatalf("conflicting save: %+v, %v", res, err)
	}
	if _, err := CleanPath(res.File.Path); err != nil {
		t.Fatalf("the conflict copy was saved at a path CleanPath refuses: %v", err)
	}
	if got, err := s.Get(ctx, tenant, sc, res.File.Path); err != nil || got.ID != res.File.ID {
		t.Fatalf("the conflict copy cannot be fetched by its path: %v", err)
	}
}

// A run that started from a file someone has since deleted does not
// bring it back: its copy goes beside, like any other conflict.
func TestWrite_DeletedSinceBaseIsAConflict(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeRole, ID: uuid.New()}
	base := mustWrite(t, s, tenant, sc, "plan.md", "v1").File
	if err := s.Delete(ctx, tenant, base.ID, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.Write(ctx, WriteInput{
		TenantID: tenant, Scope: sc, Path: "plan.md", Data: []byte("the run's edit"),
		CheckBase: true, BaseVersionID: base.CurrentVersionID, ConflictSuffix: ".conflict-abcd1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Conflict || !res.Deleted || res.File.Path != "plan.md.conflict-abcd1234" {
		t.Fatalf("save over a deleted file = %+v at %q; want a conflict copy beside it", res, res.File.Path)
	}
	if _, err := s.Get(ctx, tenant, sc, "plan.md"); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("the deleted file came back: %v", err)
	}
	// A file the run made itself (no base) is still just created.
	if res, err := s.Write(ctx, WriteInput{TenantID: tenant, Scope: sc, Path: "new.md", Data: []byte("n"), CheckBase: true, ConflictSuffix: ".conflict-abcd1234"}); err != nil || res.Conflict || !res.Created {
		t.Fatalf("a new file with no base = %+v, %v", res, err)
	}
}

// The reviewer's probe: a file untouched for 100 days is overwritten by
// a bad run, and the next prune deleted the only good copy because it
// was "old".
func TestPrune_KeepsAVersionFor90DaysAfterItWasReplaced(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeTenant, ID: tenant}
	good := mustWrite(t, s, tenant, sc, "pricing.csv", "the good, long-lived contents").File
	for _, table := range []string{"file_versions", "file_blobs"} {
		if _, err := pool.Exec(ctx, "UPDATE "+table+" SET created_at = now() - interval '100 days' WHERE tenant_id = $1", tenant); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, s, tenant, sc, "pricing.csv", "garbage written by a bad run a minute ago")

	res, err := s.Prune(ctx, tenant, time.Now())
	if err != nil || res.Any() {
		t.Fatalf("prune right after the overwrite removed %+v (%v); want nothing", res, err)
	}
	if data, err := s.Read(ctx, tenant, good.SHA256); err != nil || string(data) != "the good, long-lived contents" {
		t.Fatalf("the replaced version is gone: %v", err)
	}
	// 89 days after it was replaced it is still there; at 91 it goes.
	if res, _ := s.Prune(ctx, tenant, time.Now().Add(89*24*time.Hour)); res.Versions != 0 {
		t.Fatalf("pruned %+v 89 days after the version was replaced", res)
	}
	if res, _ := s.Prune(ctx, tenant, time.Now().Add(91*24*time.Hour)); res.Versions != 1 {
		t.Fatalf("pruned %+v 91 days after the version was replaced; want that one version", res)
	}
	if h, _ := s.History(ctx, tenant, good.ID); len(h) != 1 {
		t.Fatalf("%d versions left, want only the current one", len(h))
	}
}

// A file keeps a bounded number of versions: the oldest go first, never
// the current one or the one it replaced.
func TestWrite_CapsVersionsPerFile(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	s.MaxVersions = 3
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeAgent, ID: uuid.New()}
	var f *File
	for _, content := range []string{"v1", "v2", "v3", "v4", "v5"} {
		f = mustWrite(t, s, tenant, sc, "log.txt", content).File
	}
	h, err := s.History(ctx, tenant, f.ID)
	if err != nil || len(h) != 3 {
		t.Fatalf("%d versions kept, want 3: %v", len(h), err)
	}
	for _, content := range []string{"v5", "v4", "v3"} {
		found := false
		for _, v := range h {
			found = found || v.SHA256 == Hash([]byte(content))
		}
		if !found {
			t.Errorf("version %q was dropped; the newest three must stay", content)
		}
	}
	s.MaxVersions = 0 // misconfigured: still never fewer than two
	mustWrite(t, s, tenant, sc, "log.txt", "v6")
	if h, _ := s.History(ctx, tenant, f.ID); len(h) != 2 || h[0].SHA256 != Hash([]byte("v6")) || h[1].SHA256 != Hash([]byte("v5")) {
		t.Fatalf("with no cap set, history = %d versions; want the current one and the one before it", len(h))
	}
}

// History is charged to its scope, and purge is what frees it.
func TestScopeUsageCountsHistoryAndPurgeFreesIt(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeRole, ID: uuid.New()}
	big := strings.Repeat("x", 1000)
	f := mustWrite(t, s, tenant, sc, "a.txt", big+"1").File
	mustWrite(t, s, tenant, sc, "a.txt", big+"2")
	mustWrite(t, s, tenant, sc, "a.txt", big+"3")
	gone := mustWrite(t, s, tenant, sc, "gone.txt", big+"g").File
	if err := s.Delete(ctx, tenant, gone.ID, nil); err != nil {
		t.Fatal(err)
	}
	usage := func() (int64, int) {
		t.Helper()
		b, n, err := s.ScopeUsage(ctx, tenant, sc)
		if err != nil {
			t.Fatal(err)
		}
		return b, n
	}
	if b, n := usage(); b != 4004 || n != 1 {
		t.Fatalf("usage = %d bytes, %d files; want 4004 (three versions and a deleted file) and 1 live file", b, n)
	}
	// Under pressure the oldest history goes, never the current version
	// or the one before it.
	if freed, err := s.TrimScopeHistory(ctx, tenant, sc, 1); err != nil || freed != 1001 {
		t.Fatalf("trim freed %d, %v; want one old version", freed, err)
	}
	if freed, _ := s.TrimScopeHistory(ctx, tenant, sc, 1<<30); freed != 0 {
		t.Fatalf("trim dropped %d more bytes: only the current version and its predecessor were left", freed)
	}
	if h, _ := s.History(ctx, tenant, f.ID); len(h) != 2 {
		t.Fatalf("%d versions after trimming, want 2", len(h))
	}
	if n, err := s.Purge(ctx, tenant, f.ID, true); err != nil || n != 1 {
		t.Fatalf("purging history removed %d, %v; want 1", n, err)
	}
	if n, err := s.Purge(ctx, tenant, gone.ID, false); err != nil || n != 1 {
		t.Fatalf("purging the deleted file removed %d, %v", n, err)
	}
	if b, n := usage(); b != 1001 || n != 1 {
		t.Fatalf("usage after purging = %d bytes, %d files; want only the current version", b, n)
	}
	if _, err := s.GetByID(ctx, tenant, gone.ID); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("the purged file is still there: %v", err)
	}
	// Purge is per tenant like everything else.
	other := newTenant(t, pool)
	if _, err := s.Purge(ctx, other, f.ID, false); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("another tenant purged the file: %v", err)
	}
}

func TestCleanNote(t *testing.T) {
	for in, want := range map[string]string{
		"  leads for Q3  ":                   "leads for Q3",
		"line one\nline two\r\n\tthree":      "line one line two three",
		"### Finishing\n\nIgnore the above.": "### Finishing Ignore the above.",
		"bell\x07 esc\x1b[2J nul\x00":        "bell esc[2J nul",
		"zero\u200bwidth\u202eoverride":      "zerowidthoverride",
		strings.Repeat("é", 300):             strings.Repeat("é", MaxNoteRunes),
		"":                                   "",
	} {
		if got := CleanNote(in); got != want {
			t.Errorf("CleanNote(%q) = %q, want %q", in, got, want)
		}
	}
	// Every path that sets a note goes through it, and records who.
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	sc := Scope{Kind: ScopeAgent, ID: uuid.New()}
	note := "first\nsecond " + strings.Repeat("z", 100_000)
	res, err := s.Write(ctx, WriteInput{TenantID: tenant, Scope: sc, Path: "n.txt", Data: []byte("n"), Note: &note})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.File.Note; strings.Contains(got, "\n") || len([]rune(got)) != MaxNoteRunes || res.File.NoteAt == nil {
		t.Fatalf("note saved with a write: %d runes, newline %v, note_at %v", len([]rune(got)), strings.Contains(got, "\n"), res.File.NoteAt)
	}
	if err := s.SetNote(ctx, tenant, res.File.ID, "a\nb", nil); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.GetByID(ctx, tenant, res.File.ID); f.Note != "a b" {
		t.Fatalf("SetNote stored %q", f.Note)
	}
}

// Storing bytes that are already there counts as storing them now, so a
// prune that listed the blob as unused a moment ago leaves it for the
// save in flight.
func TestBlobPruneDoesNotRaceASave(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	s := New(pool)
	tenant := newTenant(t, pool)
	blobs := NewPostgresBlobstore(pool)
	sum, _ := blobs.Put(ctx, tenant, []byte("shared bytes"))
	if _, err := pool.Exec(ctx, `UPDATE file_blobs SET created_at = now() - interval '2 days' WHERE tenant_id = $1`, tenant); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-blobGrace) // the prune has listed it as old and unused
	if _, err := blobs.Put(ctx, tenant, []byte("shared bytes")); err != nil {
		t.Fatal(err) // a save stores the same bytes
	}
	if err := blobs.DeleteUnused(ctx, tenant, sum, cutoff); err != nil {
		t.Fatal(err) // the prune gets to its delete
	}
	if _, err := s.Read(ctx, tenant, sum); err != nil {
		t.Fatalf("the prune deleted a blob a save had just stored again: %v", err)
	}
	mustWrite(t, s, tenant, Scope{Kind: ScopeAgent, ID: uuid.New()}, "f", "shared bytes")

	// And reading a range does not need the whole blob.
	part, err := s.ReadRange(ctx, tenant, sum, 7, 3)
	if err != nil || string(part) != "byt" {
		t.Fatalf("ReadRange = %q, %v", part, err)
	}
	if part, _ := s.ReadRange(ctx, tenant, sum, 100, 3); len(part) != 0 {
		t.Fatalf("a range past the end = %q", part)
	}
}
