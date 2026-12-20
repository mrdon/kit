package services

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// Agent + user memory: that agent, only in runs whose subject is that
// person, and that person. Nobody else, by any read path.
func TestMemory_AgentUserScopeIsolation(t *testing.T) {
	w := newMemWorld(t)
	const marker, name = "DONMAIL-autopay-brewers-guild", "guild-invoices"
	id := w.save(about(w.triage, w.don), MemoryToolArgs{
		Content: marker + ": the guild invoice is on autopay, never make a task for it",
		Scope:   "agent_user", Name: name, Description: "Guild invoices are on autopay", Kind: "feedback",
	})

	w.wantRead("the agent, in a run about Don", about(w.triage, w.don), id, name, marker, true)
	w.wantRead("the same agent, in a run about Eve", about(w.triage, w.eve), id, name, marker, false)
	w.wantRead("the same agent, in a run with no subject", w.triage, id, name, marker, false)
	w.wantRead("another agent, in a run about Don", about(w.writer, w.don), id, name, marker, false)
	w.wantRead("another agent, no subject", w.writer, id, name, marker, false)
	w.wantRead("Don, the subject", w.don, id, name, marker, true)
	w.wantRead("Eve, another person", w.eve, id, name, marker, false)
	w.wantRead("Ada, an admin", w.ada, id, name, marker, false)

	// Naming the scope outright doesn't open it either.
	for who, c := range map[string]*Caller{"Eve": w.eve, "Ada": w.ada} {
		out, err := w.tool(c, "search_memories", MemoryToolArgs{Scope: "agent_user", Agent: "Inbox Triage"})
		if err != nil || strings.Contains(out, marker) {
			t.Errorf("%s listing agent_user for Inbox Triage: out=%q err=%v, want only their own (none)", who, out, err)
		}
	}
	if out, _ := w.tool(w.ada, "search_memories", MemoryToolArgs{Scope: "agent", Agent: "Inbox Triage"}); strings.Contains(out, marker) {
		t.Errorf("an admin reading the agent's own scope must not get its memory about Don: %q", out)
	}
	// A run with no subject has no agent_user scope at all.
	if _, err := w.tool(w.triage, "search_memories", MemoryToolArgs{Scope: "agent_user"}); !errors.Is(err, ErrMemoryNoSubject) {
		t.Errorf("agent_user in a run with no subject: err = %v, want ErrMemoryNoSubject", err)
	}
	if _, err := w.tool(w.triage, "save_memory", MemoryToolArgs{Content: "x", Scope: "agent_user"}); !errors.Is(err, ErrMemoryNoSubject) {
		t.Errorf("saving agent_user with no subject: err = %v, want ErrMemoryNoSubject", err)
	}
	// An agent can't point at another agent's memory by naming it.
	if _, err := w.tool(about(w.writer, w.don), "search_memories", MemoryToolArgs{Scope: "agent_user", Agent: "Inbox Triage"}); !errors.Is(err, ErrMemoryOtherAgent) {
		t.Errorf("an agent naming another agent: err = %v, want ErrMemoryOtherAgent", err)
	}
}

// Agent memory: that agent in any run, and no other run.
func TestMemory_AgentScopeIsolation(t *testing.T) {
	w := newMemWorld(t)
	const marker, name = "VOICE-instagram-150-words", "instagram-voice"
	id := w.save(w.writer, MemoryToolArgs{
		Content: marker + ": Instagram copy stays under 150 words", Scope: "agent", Name: name,
		Description: "Length limit for Instagram copy",
	})

	w.wantRead("the agent, no subject", w.writer, id, name, marker, true)
	// In a run about one person it reads that person's material, so a
	// note it left itself (which may have come out of someone else's)
	// is kept from it. What an admin wrote for it is not.
	w.wantRead("the agent, in a run about Don", about(w.writer, w.don), id, name, marker, false)
	w.wantRead("the agent, in a run about Eve", about(w.writer, w.eve), id, name, marker, false)
	const adminMarker, adminName = "HOUSE-style-from-ada", "house-style"
	adminID := w.save(w.ada, MemoryToolArgs{Content: adminMarker + ": sign off as the taproom team", Scope: "agent", Agent: "Copywriter",
		Name: adminName, Description: "House style"})
	w.wantRead("the agent, an admin's note, no subject", w.writer, adminID, adminName, adminMarker, true)
	w.wantRead("the agent, an admin's note, in a run about Don", about(w.writer, w.don), adminID, adminName, adminMarker, true)
	w.wantRead("another agent in the same role", w.triage, id, name, marker, false)
	w.wantRead("another agent, in a run about Don", about(w.triage, w.don), id, name, marker, false)
	w.wantRead("Don, in the agent's role", w.don, id, name, marker, false)
	w.wantRead("Eve", w.eve, id, name, marker, false)

	// "user" is the same place for an agent (what P1 agents already used).
	if out, _ := w.tool(w.writer, "search_memories", MemoryToolArgs{Scope: "user"}); !strings.Contains(out, marker) {
		t.Errorf("an agent's scope 'user' should be its own memory, got %q", out)
	}
	// People can't address it, except an admin who names the agent.
	if _, err := w.tool(w.don, "search_memories", MemoryToolArgs{Scope: "agent", Agent: "Copywriter"}); !errors.Is(err, ErrMemoryAgentAdmin) {
		t.Errorf("a non-admin reading an agent's scope: err = %v, want ErrMemoryAgentAdmin", err)
	}
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{Content: "x", Scope: "agent", Agent: "Copywriter"}); !errors.Is(err, ErrMemoryAgentAdmin) {
		t.Errorf("a non-admin writing an agent's scope: err = %v, want ErrMemoryAgentAdmin", err)
	}
	if out, _ := w.tool(w.ada, "search_memories", MemoryToolArgs{}); strings.Contains(out, marker) {
		t.Errorf("an admin's ordinary listing must not include agent memory: %q", out)
	}
	out, err := w.tool(w.ada, "search_memories", MemoryToolArgs{Scope: "agent", Agent: "Copywriter"})
	if err != nil || !strings.Contains(out, marker) {
		t.Errorf("an admin naming the agent should read its memory: out=%q err=%v", out, err)
	}
	if out, _ := w.tool(w.ada, "search_memories", MemoryToolArgs{Scope: "agent", Agent: "Inbox Triage"}); strings.Contains(out, marker) {
		t.Errorf("an admin reading one agent's scope got another's: %q", out)
	}
}

// Tenant and role memory keep working as before, for people and agents,
// including rows written before the new columns existed.
func TestMemory_TenantAndRoleScopeUnchanged(t *testing.T) {
	w := newMemWorld(t)
	tenantID := w.save(w.eve, MemoryToolArgs{Content: "TENANTFACT we close at nine on Sundays", Scope: "tenant"})
	roleID := w.save(w.don, MemoryToolArgs{Content: "ROLEFACT marketing never posts prices", Scope: memRole})
	ownID := w.save(w.don, MemoryToolArgs{Content: "OWNFACT Don prefers decaf"})

	// A row as migration 064 left them: no kind, name or agent columns.
	scopeID, err := models.GetOrCreateScope(w.ctx, w.pool, w.tenant.ID, nil, nil)
	if err != nil {
		t.Fatalf("tenant scope: %v", err)
	}
	if _, err := w.pool.Exec(w.ctx, `INSERT INTO memories (id, tenant_id, content, scope_id) VALUES ($1, $2, $3, $4)`,
		uuid.New(), w.tenant.ID, "LEGACYFACT the walk-in is at 38F", scopeID); err != nil {
		t.Fatalf("inserting legacy row: %v", err)
	}

	sees := func(c *Caller, marker string) bool {
		out, err := w.tool(c, "search_memories", MemoryToolArgs{Query: marker})
		if err != nil {
			t.Fatalf("search %s: %v", marker, err)
		}
		return strings.Contains(out, marker)
	}
	for _, tc := range []struct {
		who    string
		c      *Caller
		marker string
		want   bool
	}{
		{"Eve / tenant", w.eve, "TENANTFACT", true},
		{"Don / tenant", w.don, "TENANTFACT", true},
		{"agent / tenant", w.writer, "TENANTFACT", true},
		{"Eve / legacy tenant", w.eve, "LEGACYFACT", true},
		{"agent / legacy tenant", w.writer, "LEGACYFACT", true},
		{"Don / his role", w.don, "ROLEFACT", true},
		{"agent in the role / role", w.writer, "ROLEFACT", true},
		{"Eve, not in the role / role", w.eve, "ROLEFACT", false},
		{"Don / his own", w.don, "OWNFACT", true},
		{"Eve / Don's own", w.eve, "OWNFACT", false},
		{"Ada / Don's own", w.ada, "OWNFACT", false},
		{"agent / Don's own", about(w.writer, w.don), "OWNFACT", false},
	} {
		if got := sees(tc.c, tc.marker); got != tc.want {
			t.Errorf("%s: sees %s = %v, want %v", tc.who, tc.marker, got, tc.want)
		}
	}

	// Writes: an agent never writes tenant scope, and only roles it holds.
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "x", Scope: "tenant"}); !errors.Is(err, ErrAgentTenantMemory) {
		t.Errorf("agent saving tenant scope: err = %v, want ErrAgentTenantMemory", err)
	}
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "x", Scope: "kitchen"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent saving a role it doesn't hold: err = %v, want ErrForbidden", err)
	}
	if _, err := w.tool(w.eve, "save_memory", MemoryToolArgs{Content: "x", Scope: memRole}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a person saving a role they don't hold: err = %v, want ErrForbidden", err)
	}
	if _, err := w.tool(w.writer, "save_memory", MemoryToolArgs{Content: "ROLEFACT2 from the agent", Scope: memRole}); err != nil {
		t.Errorf("agent saving a role it holds: %v", err)
	}

	// Forgetting: an agent can't touch tenant memory, a person's own, or
	// what a person wrote for a role; it can prune what it wrote there
	// itself. People: admins as before, others what they wrote.
	for what, id := range map[string]uuid.UUID{"tenant memory": tenantID, "Don's own memory": ownID, "Don's role memory": roleID} {
		if _, err := w.tool(w.writer, "forget_memory", MemoryToolArgs{MemoryID: id.String()}); !errors.Is(err, ErrMemoryGone) {
			t.Errorf("agent forgetting %s: err = %v, want ErrMemoryGone", what, err)
		}
	}
	if _, err := w.tool(w.don, "forget_memory", MemoryToolArgs{MemoryID: tenantID.String()}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("a non-admin forgetting tenant memory someone else wrote: err = %v, want ErrMemoryGone", err)
	}
	if w.content(tenantID) == "" || w.content(ownID) == "" || w.content(roleID) == "" {
		t.Fatal("a refused forget deleted the memory")
	}
	var agentsOwn uuid.UUID
	_ = w.pool.QueryRow(w.ctx, `SELECT id FROM memories WHERE tenant_id = $1 AND content LIKE 'ROLEFACT2%'`, w.tenant.ID).Scan(&agentsOwn)
	if _, err := w.tool(w.writer, "forget_memory", MemoryToolArgs{MemoryID: agentsOwn.String()}); err != nil {
		t.Errorf("agent forgetting the role memory it wrote: %v", err)
	}
	if _, err := w.tool(w.don, "forget_memory", MemoryToolArgs{MemoryID: ownID.String()}); err != nil {
		t.Errorf("a person forgetting their own memory: %v", err)
	}
	if _, err := w.tool(w.ada, "forget_memory", MemoryToolArgs{MemoryID: tenantID.String()}); err != nil {
		t.Errorf("an admin forgetting tenant memory: %v", err)
	}
}

// Every tool path, handed an id or name from a scope the caller can't
// reach or from another tenant, answers as if it didn't exist and leaves
// the row alone.
func TestMemory_HostileIDsAndNames(t *testing.T) {
	w := newMemWorld(t)
	other := w.newTenant()
	for _, r := range []string{models.RoleAdmin, models.RoleMember, memRole} {
		if _, err := models.GetOrCreateRole(w.ctx, w.pool, other.ID, r, r); err != nil {
			t.Fatalf("creating role: %v", err)
		}
	}
	mallory := w.person(other, "Mallory Admin", models.RoleAdmin)
	// Same agent name in the other tenant, in a run about its own admin.
	twin := about(w.agent(other, "Inbox Triage", memRole), mallory)

	victims := map[string]uuid.UUID{
		"agent+user (Triage about Don)": w.save(about(w.triage, w.don), MemoryToolArgs{Content: "SECRET-AU", Scope: "agent_user", Name: "secret"}),
		"agent (Triage)":                w.save(w.triage, MemoryToolArgs{Content: "SECRET-AGENT", Scope: "agent", Name: "secret"}),
		"role (marketing)":              w.save(w.don, MemoryToolArgs{Content: "SECRET-ROLE", Scope: memRole, Name: "secret"}),
		"user (Don)":                    w.save(w.don, MemoryToolArgs{Content: "SECRET-USER", Scope: "user", Name: "secret"}),
	}
	attackers := map[string]*Caller{
		"Eve (same tenant, no role)":           w.eve,
		"Copywriter in a run about Eve":        about(w.writer, w.eve),
		"Inbox Triage in a run about Eve":      about(w.triage, w.eve),
		"Mallory (other tenant's admin)":       mallory,
		"other tenant's Inbox Triage about M.": twin,
	}
	// What each attacker legitimately reaches, so the loop below only
	// asserts on what must be refused.
	allowed := map[string]map[string]bool{
		"Copywriter in a run about Eve":   {"role (marketing)": true},
		"Inbox Triage in a run about Eve": {"role (marketing)": true, "agent (Triage)": true},
	}
	for who, c := range attackers {
		for what, id := range victims {
			if allowed[who][what] {
				continue
			}
			if out, err := w.tool(c, "get_memory", MemoryToolArgs{MemoryID: id.String()}); !errors.Is(err, ErrMemoryGone) {
				t.Errorf("%s get_memory by id on %s: out=%q err=%v, want ErrMemoryGone", who, what, out, err)
			}
			if _, err := w.tool(c, "save_memory", MemoryToolArgs{MemoryID: id.String(), Content: "PWNED"}); !errors.Is(err, ErrMemoryGone) {
				t.Errorf("%s editing %s: err=%v, want ErrMemoryGone", who, what, err)
			}
			if _, err := w.tool(c, "forget_memory", MemoryToolArgs{MemoryID: id.String()}); !errors.Is(err, ErrMemoryGone) {
				t.Errorf("%s forgetting %s: err=%v, want ErrMemoryGone", who, what, err)
			}
			if got := w.content(id); !strings.HasPrefix(got, "SECRET-") {
				t.Errorf("%s changed %s: content is now %q", who, what, got)
			}
		}
		// By name and by search they get at most what they may read.
		for _, args := range []MemoryToolArgs{{Name: "secret"}, {Query: "SECRET"}, {}} {
			tool := "search_memories"
			if args.Name != "" {
				tool = "get_memory"
			}
			out, _ := w.tool(c, tool, args)
			for what := range victims {
				marker := map[string]string{"agent+user (Triage about Don)": "SECRET-AU", "agent (Triage)": "SECRET-AGENT",
					"role (marketing)": "SECRET-ROLE", "user (Don)": "SECRET-USER"}[what]
				if strings.Contains(out, marker) && !allowed[who][what] {
					t.Errorf("%s reached %s through %s %+v", who, what, tool, args)
				}
			}
		}
	}

	// The admin of the same tenant: may not read or change memory about
	// Don, but may still forget shared and agent memory by id.
	au := victims["agent+user (Triage about Don)"]
	if _, err := w.tool(w.ada, "save_memory", MemoryToolArgs{MemoryID: au.String(), Content: "PWNED"}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("admin editing memory about Don: err=%v, want ErrMemoryGone", err)
	}
	if _, err := w.tool(w.ada, "forget_memory", MemoryToolArgs{MemoryID: au.String()}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("admin forgetting memory about Don: err=%v, want ErrMemoryGone", err)
	}
	if w.content(au) != "SECRET-AU" {
		t.Error("the admin changed an agent's memory about Don")
	}
	// A garbage id is the same answer, not an error from the database.
	if _, err := w.tool(w.eve, "get_memory", MemoryToolArgs{MemoryID: "not-a-uuid"}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("get_memory with a malformed id: err=%v, want ErrMemoryGone", err)
	}
}

// "What do you remember about me?": a person lists, edits and deletes what
// agents hold about them, and nobody else's.
func TestMemory_UserListsAndEditsTheirOwnAgentMemories(t *testing.T) {
	w := newMemWorld(t)
	mine := w.save(about(w.triage, w.don), MemoryToolArgs{Content: "ABOUT-DON ignore the weekly digest", Scope: "agent_user", Name: "digest"})
	theirs := w.save(about(w.triage, w.eve), MemoryToolArgs{Content: "ABOUT-EVE ignore vendor spam", Scope: "agent_user", Name: "spam"})
	w.save(about(w.writer, w.don), MemoryToolArgs{Content: "ABOUT-DON-2 likes short captions", Scope: "agent_user", Name: "captions"})

	out, err := w.tool(w.don, "search_memories", MemoryToolArgs{Scope: "agent_user"})
	if err != nil || !strings.Contains(out, "ABOUT-DON ") || !strings.Contains(out, "ABOUT-DON-2") || strings.Contains(out, "ABOUT-EVE") {
		t.Fatalf("Don listing what agents remember about him: err=%v out=\n%s", err, out)
	}
	if !strings.Contains(out, "agent:Inbox Triage, about Don") {
		t.Errorf("each line should say which agent holds it, got:\n%s", out)
	}
	one, _ := w.tool(w.don, "search_memories", MemoryToolArgs{Scope: "agent_user", Agent: "Copywriter"})
	if !strings.Contains(one, "ABOUT-DON-2") || strings.Contains(one, "ABOUT-DON ") {
		t.Errorf("narrowing to one agent: got\n%s", one)
	}

	// Edit his own in place; the id stays, the agent reads the new text.
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{MemoryID: mine.String(), Content: "ABOUT-DON actually keep the digest"}); err != nil {
		t.Fatalf("Don editing a memory about himself: %v", err)
	}
	if got, _ := w.tool(about(w.triage, w.don), "get_memory", MemoryToolArgs{Name: "digest"}); !strings.Contains(got, "actually keep the digest") {
		t.Errorf("the agent should read Don's edit, got %q", got)
	}
	// He can add one himself, for an agent he names.
	added, err := w.tool(w.don, "save_memory", MemoryToolArgs{Content: "ABOUT-DON-3 file receipts under Finance", Scope: "agent_user", Agent: "Inbox Triage", Name: "receipts"})
	if err != nil {
		t.Fatalf("Don saving an agent_user memory about himself: %v (%s)", err, added)
	}
	if got, _ := w.tool(about(w.triage, w.don), "get_memory", MemoryToolArgs{Name: "receipts"}); !strings.Contains(got, "ABOUT-DON-3") {
		t.Errorf("the agent should see what Don saved for it, got %q", got)
	}
	if got, _ := w.tool(about(w.triage, w.eve), "search_memories", MemoryToolArgs{}); strings.Contains(got, "ABOUT-DON") {
		t.Errorf("Don's memories reached a run about Eve: %s", got)
	}

	// Eve's stay out of his reach.
	if _, err := w.tool(w.don, "save_memory", MemoryToolArgs{MemoryID: theirs.String(), Content: "PWNED"}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("Don editing Eve's: err=%v, want ErrMemoryGone", err)
	}
	if _, err := w.tool(w.don, "forget_memory", MemoryToolArgs{MemoryID: theirs.String()}); !errors.Is(err, ErrMemoryGone) {
		t.Errorf("Don forgetting Eve's: err=%v, want ErrMemoryGone", err)
	}
	if _, err := w.tool(w.don, "forget_memory", MemoryToolArgs{MemoryID: mine.String()}); err != nil {
		t.Errorf("Don forgetting his own: %v", err)
	}
	if w.content(mine) != "" || w.content(theirs) == "" {
		t.Error("forget removed the wrong rows")
	}
}
