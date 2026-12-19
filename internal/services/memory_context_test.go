package services

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mrdon/kit/internal/models"
)

// A person's chat gets the facts that bear on what they said, not simply
// the newest five, and never what an agent holds.
func TestMemoryContext_PeopleGetRelevantFacts(t *testing.T) {
	w := newMemWorld(t)
	// The oldest memory is the one that matters for the question.
	w.save(w.don, MemoryToolArgs{Content: "The kegerator in the taproom leaks when the CO2 line is overtightened."})
	for i := range 12 {
		w.save(w.don, MemoryToolArgs{Content: fmt.Sprintf("Filler note %d about parking and the back gate.", i)})
	}
	w.save(about(w.triage, w.don), MemoryToolArgs{Content: "AGENTONLY kegerator invoices go to Finance", Scope: "agent_user", Name: "kegerator-invoices"})
	w.save(w.writer, MemoryToolArgs{Content: "AGENTONLY kegerator copy is playful", Scope: "agent", Name: "kegerator-copy"})

	got := BuildKnowledgeContextFor(w.ctx, w.pool, w.don, w.tenant, "why is the kegerator leaking again?")
	if !strings.Contains(got, "## Remembered Facts") || !strings.Contains(got, "CO2 line is overtightened") {
		t.Errorf("the relevant memory should be in the prompt even though 12 are newer:\n%s", got)
	}
	if n := strings.Count(got, "Filler note"); n != contextFactLimit-1 {
		t.Errorf("the rest should be filled with the newest up to %d in all, got %d fillers", contextFactLimit, n)
	}
	if strings.Contains(got, "AGENTONLY") {
		t.Errorf("agent-held memory leaked into a person's prompt:\n%s", got)
	}

	// With nothing to be relevant to (the MCP resource), it is the newest.
	plain := BuildKnowledgeContext(w.ctx, w.pool, w.don, w.tenant)
	if strings.Contains(plain, "CO2 line") || !strings.Contains(plain, "Filler note 11") {
		t.Errorf("with no message the newest memories are used:\n%s", plain)
	}
	// Someone else asking the same thing gets none of Don's.
	if other := BuildKnowledgeContextFor(w.ctx, w.pool, w.eve, w.tenant, "why is the kegerator leaking again?"); strings.Contains(other, "CO2 line") {
		t.Error("Don's memory was retrieved for Eve")
	}
	// Words the tsquery parser would choke on must not break the prompt.
	odd := BuildKnowledgeContextFor(w.ctx, w.pool, w.don, w.tenant, `kegerator & (co2 | "line") :* !`)
	if !strings.Contains(odd, "CO2 line is overtightened") {
		t.Errorf("operator characters in the message should be harmless:\n%s", odd)
	}
}

// An agent run's prompt carries an index, not bodies, drawn only from the
// run's scopes, with each scope capped.
func TestMemoryContext_AgentIndex(t *testing.T) {
	w := newMemWorld(t)
	w.save(w.writer, MemoryToolArgs{Content: "BODY-OWN keep Instagram copy under 150 words", Scope: "agent", Kind: "feedback",
		Name: "instagram-voice", Description: "Length limit for Instagram copy"})
	w.save(about(w.writer, w.don), MemoryToolArgs{Content: "BODY-DON he likes puns", Scope: "agent_user",
		Name: "don-puns", Description: "Don's taste in captions"})
	w.save(about(w.writer, w.eve), MemoryToolArgs{Content: "BODY-EVE she hates puns", Scope: "agent_user",
		Name: "eve-puns", Description: "Eve's taste in captions"})
	w.save(w.triage, MemoryToolArgs{Content: "BODY-OTHER triage heuristics", Scope: "agent",
		Name: "triage-rules", Description: "How triage sorts mail"})
	w.save(w.don, MemoryToolArgs{Content: "BODY-ROLE never post prices", Scope: memRole, Kind: "feedback",
		Name: "no-prices", Description: "No prices in social posts"})
	w.save(w.eve, MemoryToolArgs{Content: "BODY-TENANT we close at nine on Sundays", Scope: "tenant"})
	w.save(w.don, MemoryToolArgs{Content: "BODY-PRIVATE Don's own note", Name: "don-private", Description: "Private to Don"})

	idx := BuildKnowledgeContext(w.ctx, w.pool, about(w.writer, w.don), w.tenant)
	for _, want := range []string{
		"## Memory",
		"instagram-voice [feedback] — Length limit for Instagram copy",
		"don-puns [fact] — Don's taste in captions",
		"no-prices [feedback] — No prices in social posts",
		"Role marketing",
		// No name: listed by id with the start of the body as its description.
		"[fact] — BODY-TENANT we close at nine on Sundays",
		"(memory_id ",
	} {
		if !strings.Contains(idx, want) {
			t.Errorf("index is missing %q:\n%s", want, idx)
		}
	}
	for _, not := range []string{
		"BODY-OWN", "BODY-DON", "BODY-ROLE", // named memories show no body
		"eve-puns", "BODY-EVE", // another subject
		"triage-rules", "BODY-OTHER", // another agent
		"don-private", "BODY-PRIVATE", // a person's own
		"## Remembered Facts", // the old five-newest block
	} {
		if strings.Contains(idx, not) {
			t.Errorf("index should not contain %q:\n%s", not, idx)
		}
	}
	// The same agent with no subject, and for Eve.
	if plain := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant); strings.Contains(plain, "don-puns") || strings.Contains(plain, "eve-puns") {
		t.Errorf("a run with no subject lists agent_user memory:\n%s", plain)
	}
	if forEve := BuildKnowledgeContext(w.ctx, w.pool, about(w.writer, w.eve), w.tenant); !strings.Contains(forEve, "eve-puns") || strings.Contains(forEve, "don-puns") {
		t.Errorf("a run about Eve should list hers and not Don's:\n%s", forEve)
	}

	// A scope past the cap (people may fill a role's) shows the cap and
	// says how many are left out.
	scopeID, err := models.GetOrCreateScope(w.ctx, w.pool, w.tenant.ID, &w.writer.RoleIDs[0], nil)
	if err != nil {
		t.Fatalf("role scope: %v", err)
	}
	var roleName string
	_ = w.pool.QueryRow(w.ctx, `SELECT name FROM roles WHERE id = $1`, w.writer.RoleIDs[0]).Scan(&roleName)
	if _, err := w.pool.Exec(w.ctx, `
		INSERT INTO memories (id, tenant_id, content, scope_id, name, description)
		SELECT gen_random_uuid(), $1, 'bulk', $2, 'bulk-' || g, 'Bulk entry'
		  FROM generate_series(1, $3) g`, w.tenant.ID, scopeID, MemoryScopeCap+5); err != nil {
		t.Fatalf("filling role scope: %v", err)
	}
	big := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant)
	section := big[strings.Index(big, "### Role "+roleName):]
	if next := strings.Index(section[4:], "### "); next > 0 {
		section = section[:next+4]
	}
	if n := strings.Count(section, "\n- "); n != MemoryScopeCap {
		t.Errorf("a scope's index lines = %d, want the cap %d", n, MemoryScopeCap)
	}
	if !strings.Contains(section, "more not shown") {
		t.Errorf("an over-full scope should say some are not shown:\n%s", section[len(section)-300:])
	}
}
