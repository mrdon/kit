package services

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// save_memory takes kind, name, description and expires_at; a name is one
// value per scope; an expired memory is returned by nothing.
func TestMemory_SaveFieldsAndExpiry(t *testing.T) {
	w := newMemWorld(t)

	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{Content: "x", Kind: "opinion"}); err == nil || !strings.Contains(err.Error(), "fact, feedback or reference") {
		t.Errorf("an unknown kind should be refused with the allowed ones, got %v", err)
	}
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{Content: "x", ExpiresAt: "2001-01-01"}); err == nil || !strings.Contains(err.Error(), "past") {
		t.Errorf("an end date in the past should be refused, got %v", err)
	}
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{Content: "x", ExpiresAt: "soonish"}); err == nil {
		t.Error("an unparseable end date should be refused")
	}

	until := time.Now().AddDate(0, 0, 10)
	out, err := w.tool(w.don, "save_memory", MemoryToolArgs{
		Content: "SUPPLIER the hop supplier's portal is at hops.example", Scope: memRole, Kind: "reference",
		Name: "hop-portal", Description: "Where to order hops", ExpiresAt: until.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatalf("saving with every field: %v", err)
	}
	var kind, name, desc string
	var expires *time.Time
	var id uuid.UUID
	if err := w.pool.QueryRow(w.ctx, `SELECT id, kind, name, description, expires_at FROM memories
		WHERE tenant_id = $1 AND name = 'hop-portal'`, w.tenant.ID).Scan(&id, &kind, &name, &desc, &expires); err != nil {
		t.Fatalf("loading saved row: %v", err)
	}
	if kind != "reference" || desc != "Where to order hops" || expires == nil {
		t.Errorf("stored kind=%q description=%q expires=%v", kind, desc, expires)
	}
	// A bare date runs through the end of that day (the caller is on UTC).
	wantEnd := time.Date(until.Year(), until.Month(), until.Day(), 23, 59, 59, 0, time.UTC)
	if expires != nil && !expires.Equal(wantEnd) {
		t.Errorf("expires_at = %v, want the end of the given day %v", expires, wantEnd)
	}
	if !strings.Contains(out, id.String()) {
		t.Errorf("the save result should carry the new id, got %q", out)
	}

	// The same name in the same scope overwrites; in another scope it
	// is a different memory.
	out, err = w.tool(w.don, "save_memory", MemoryToolArgs{Content: "SUPPLIER moved to hops2.example", Scope: memRole, Name: "Hop-Portal"})
	if err != nil || !strings.Contains(out, "Updated the existing memory ["+id.String()) {
		t.Errorf("re-saving a name should overwrite in place: out=%q err=%v", out, err)
	}
	w.save(w.don, MemoryToolArgs{Content: "SUPPLIER my own login note", Scope: "user", Name: "hop-portal"})
	var n int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM memories WHERE tenant_id = $1 AND lower(name) = 'hop-portal'`, w.tenant.ID).Scan(&n)
	if n != 2 {
		t.Errorf("rows named hop-portal = %d, want 2 (one per scope)", n)
	}
	got, err := w.tool(w.don, "get_memory", MemoryToolArgs{Name: "hop-portal"})
	if err != nil || !strings.Contains(got, "hops2.example") || !strings.Contains(got, "my own login note") ||
		!strings.Contains(got, "role:"+memRole) || strings.Contains(got, "hops.example") {
		t.Errorf("get by a name held in two scopes should return both, labelled, with the new body: %q (%v)", got, err)
	}
	if got, _ := w.tool(w.don, "get_memory", MemoryToolArgs{Name: "hop-portal", Scope: "user"}); strings.Contains(got, "hops2.example") {
		t.Errorf("narrowing get_memory to scope 'user' still returned the role's: %q", got)
	}
	if got, _ := w.tool(w.don, "search_memories", MemoryToolArgs{Kind: "reference"}); !strings.Contains(got, "hops2.example") || strings.Contains(got, "my own login note") {
		t.Errorf("listing kind reference: %q", got)
	}

	// Expire it. (The row's own clock, not a literal date.)
	if _, err := w.pool.Exec(w.ctx, `UPDATE memories SET expires_at = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatalf("expiring: %v", err)
	}
	w.wantRead("Don, after it expired", w.don, id, "hop-portal", "hops2.example", false)
	w.wantRead("an agent in the role, after it expired", w.writer, id, "hop-portal", "hops2.example", false)
	if ctx := BuildKnowledgeContextFor(w.ctx, w.pool, w.don, w.tenant, "where do I order hops"); strings.Contains(ctx, "hops2.example") {
		t.Error("an expired memory is still in a person's prompt")
	}
	if ctx := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant); strings.Contains(ctx, "Where to order hops") {
		t.Error("an expired memory is still in an agent's index")
	}
	// Editing can lift the end date again.
	if _, err := w.tool(w.ada, "save_memory", MemoryToolArgs{MemoryID: id.String(), ExpiresAt: "never"}); err != nil {
		t.Fatalf("admin clearing the end date: %v", err)
	}
	if got, _ := w.tool(w.don, "get_memory", MemoryToolArgs{MemoryID: id.String()}); !strings.Contains(got, "hops2.example") {
		t.Errorf("after clearing the end date the memory should be back: %q", got)
	}
}

// A scope an agent writes to holds at most MemoryScopeCap live memories.
// The save that would exceed it fails and says to merge or prune.
func TestMemory_SaveOverCapFails(t *testing.T) {
	w := newMemWorld(t)
	first := w.save(w.writer, MemoryToolArgs{Content: "CAPFACT number one", Scope: "agent", Name: "one"})
	scopeID, err := models.GetOrCreateScope(w.ctx, w.pool, w.tenant.ID, nil, &w.writer.UserID)
	if err != nil {
		t.Fatalf("agent scope: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `
		INSERT INTO memories (id, tenant_id, content, scope_id, agent_user_id, name)
		SELECT gen_random_uuid(), $1, 'filler ' || g, $2, $3, 'filler-' || g
		  FROM generate_series(1, $4) g`, w.tenant.ID, scopeID, w.writer.UserID, MemoryScopeCap-1); err != nil {
		t.Fatalf("filling the scope: %v", err)
	}

	_, err = w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "one too many", Scope: "agent", Name: "overflow"})
	if !errors.Is(err, ErrMemoryFull) {
		t.Fatalf("saving past the cap: err = %v, want ErrMemoryFull", err)
	}
	for _, word := range []string{"Merge", "forget", strconv.Itoa(MemoryScopeCap)} {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("the refusal should tell the agent to merge or prune (%q missing): %s", word, err)
		}
	}
	// Updating what is there is how you merge, so it still works at the cap.
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "CAPFACT merged one and two", Scope: "agent", Name: "one"}); err != nil {
		t.Errorf("overwriting a name at the cap: %v", err)
	}
	// The cap is per scope: the same agent's memory about Don has room,
	// and so does a person's own, which has no cap.
	if _, err := w.tool(about(w.writer, w.don), "save_memory", MemoryToolArgs{Content: "fits", Scope: "agent_user", Name: "fits"}); err != nil {
		t.Errorf("a different scope should not be full: %v", err)
	}
	// Prune one, and the save goes through.
	if _, err := w.tool(w.writer, "forget_memory", MemoryToolArgs{MemoryID: first.String()}); err != nil {
		t.Fatalf("agent pruning its own memory: %v", err)
	}
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "now it fits", Scope: "agent", Name: "overflow"}); err != nil {
		t.Errorf("saving after pruning: %v", err)
	}
	// Expired rows don't hold a place.
	if _, err := w.pool.Exec(w.ctx, `UPDATE memories SET expires_at = now() - interval '1 minute'
		WHERE tenant_id = $1 AND name = 'filler-1'`, w.tenant.ID); err != nil {
		t.Fatalf("expiring a filler: %v", err)
	}
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "takes the expired one's place", Scope: "agent", Name: "second-wind"}); err != nil {
		t.Errorf("an expired memory should not count toward the cap: %v", err)
	}
}

// last_read_at moves when a body is read with get_memory, and only then.
func TestMemory_LastReadAtStampedOnBodyRead(t *testing.T) {
	w := newMemWorld(t)
	id := w.save(w.writer, MemoryToolArgs{Content: "READFACT the body", Scope: "agent", Name: "readme", Description: "A thing to read"})
	lastRead := func() *time.Time {
		var at *time.Time
		if err := w.pool.QueryRow(w.ctx, `SELECT last_read_at FROM memories WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatalf("loading last_read_at: %v", err)
		}
		return at
	}
	if lastRead() != nil {
		t.Fatal("a memory nobody has read should have no last_read_at")
	}
	_, _ = w.tool(w.writer, "search_memories", MemoryToolArgs{Query: "READFACT"})
	_ = BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant)
	_, _ = w.tool(w.triage, "get_memory", MemoryToolArgs{MemoryID: id.String()}) // refused: not a read
	if lastRead() != nil {
		t.Error("a search, the prompt index or a refused read should not count as reading the body")
	}
	if _, err := w.tool(w.writer, "get_memory", MemoryToolArgs{Name: "readme"}); err != nil {
		t.Fatalf("get_memory: %v", err)
	}
	if lastRead() == nil {
		t.Error("get_memory should stamp last_read_at")
	}
}

// The tools behind standing instructions: a feedback memory saved with a
// scope and an end date, a clash found before and at the save, and one
// instruction replacing another in place.
func TestStandingInstructions_SaveClashAndReplace(t *testing.T) {
	w := newMemWorld(t)
	until := time.Now().AddDate(0, 1, 0).Format("2006-01-02")

	// Step 4 of the guidance: nothing in the scope yet.
	if out, err := w.tool(w.don, "search_memories", MemoryToolArgs{Kind: "feedback", Scope: memRole}); err != nil || !strings.Contains(out, "No relevant memories") {
		t.Fatalf("looking for clashes in an empty scope: out=%q err=%v", out, err)
	}
	out, err := w.tool(w.don, "save_memory", MemoryToolArgs{
		Content: "Never post prices on social media.", Scope: memRole, Kind: "feedback",
		Name: "no-prices", Description: "No prices in social posts", ExpiresAt: until,
	})
	if err != nil {
		t.Fatalf("saving the instruction: %v", err)
	}
	if strings.Contains(out, "Other standing instructions") {
		t.Errorf("the first instruction in a scope has nothing to clash with: %q", out)
	}
	first := w.onlyFeedbackID(memRole)

	// It is in force: in the prompt of people in the role and in the
	// index of agents in it, with its end date; not for anyone else.
	donPrompt := BuildKnowledgeContextFor(w.ctx, w.pool, w.don, w.tenant, "what's on tap")
	if !strings.Contains(donPrompt, "## Standing Instructions") || !strings.Contains(donPrompt, "(role:marketing) Never post prices on social media. [until "+until+"]") {
		t.Errorf("a role member's prompt should carry the instruction in full with its end date:\n%s", donPrompt)
	}
	if evePrompt := BuildKnowledgeContextFor(w.ctx, w.pool, w.eve, w.tenant, "prices"); strings.Contains(evePrompt, "Never post prices") {
		t.Error("the instruction reached someone outside the role")
	}
	if idx := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant); !strings.Contains(idx, "no-prices [feedback] — No prices in social posts") {
		t.Errorf("an agent in the role should have it in its index:\n%s", idx)
	}

	// A second instruction arrives. Searching the scope first finds the
	// existing one...
	found, _ := w.tool(w.don, "search_memories", MemoryToolArgs{Kind: "feedback", Scope: memRole})
	if !strings.Contains(found, first.String()) || !strings.Contains(found, "Never post prices") {
		t.Errorf("searching feedback in the scope should find the existing instruction: %q", found)
	}
	// ...and even without searching, the save itself lists it (and only
	// what shares the scope: Don's personal instruction is not a clash).
	w.save(w.don, MemoryToolArgs{Content: "Always reply to me in bullet points.", Kind: "feedback"})
	out, err = w.tool(w.don, "save_memory", MemoryToolArgs{
		Content: "Always include the pint price in happy hour posts.", Scope: memRole, Kind: "feedback", Name: "happy-hour-price",
	})
	if err != nil {
		t.Fatalf("saving a clashing instruction: %v", err)
	}
	if !strings.Contains(out, "Other standing instructions already in this scope") || !strings.Contains(out, first.String()) ||
		!strings.Contains(out, "Never post prices") {
		t.Errorf("the save should list the instruction it may clash with: %q", out)
	}
	if strings.Contains(out, "bullet points") {
		t.Error("a clash list crossed scopes")
	}

	// The person says "replace it": the old row is rewritten in place.
	var second uuid.UUID
	_ = w.pool.QueryRow(w.ctx, `SELECT id FROM memories WHERE tenant_id = $1 AND name = 'happy-hour-price'`, w.tenant.ID).Scan(&second)
	if _, err := w.tool(w.ada, "forget_memory", MemoryToolArgs{MemoryID: second.String()}); err != nil {
		t.Fatalf("dropping the duplicate: %v", err)
	}
	out, err = w.tool(w.ada, "save_memory", MemoryToolArgs{
		MemoryID: first.String(), Content: "Prices only in happy hour posts, nowhere else.", ExpiresAt: "never",
	})
	if err != nil || !strings.Contains(out, "Updated the existing memory ["+first.String()) {
		t.Fatalf("replacing in place: out=%q err=%v", out, err)
	}
	if got := w.onlyFeedbackID(memRole); got != first {
		t.Errorf("after a replace there should be one instruction, the same row: got %s want %s", got, first)
	}
	donPrompt = BuildKnowledgeContextFor(w.ctx, w.pool, w.don, w.tenant, "")
	if !strings.Contains(donPrompt, "Prices only in happy hour posts") || strings.Contains(donPrompt, "Never post prices") || strings.Contains(donPrompt, "[until") {
		t.Errorf("the prompt should carry the replacement, without the old text or end date:\n%s", donPrompt)
	}
	// Another member of the role, who didn't write it, can't rewrite the
	// team's instruction (Ada wrote it last).
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{MemoryID: first.String(), Content: "PWNED"}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("a non-admin editing role memory they didn't write: err = %v, want ErrMemoryGone", err)
	}
}

// onlyFeedbackID returns the id of the single feedback memory in a role's
// scope, failing if there isn't exactly one.
func (w *memWorld) onlyFeedbackID(role string) uuid.UUID {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `
		SELECT m.id FROM memories m
		  JOIN scopes sc ON sc.id = m.scope_id
		  JOIN roles r ON r.id = sc.role_id
		 WHERE m.tenant_id = $1 AND r.name = $2 AND m.kind = 'feedback'`, w.tenant.ID, role)
	if err != nil {
		w.t.Fatalf("listing feedback: %v", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			w.t.Fatalf("scanning: %v", err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 {
		w.t.Fatalf("feedback memories in role %s = %d, want exactly 1", role, len(ids))
	}
	return ids[0]
}
