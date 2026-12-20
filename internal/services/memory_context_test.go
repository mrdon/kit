package services

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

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
		"BODY-OWN", "BODY-DON", // the agent's own named memories show no body
		// A note the agent left itself is kept out of a run about one
		// person: it may have come out of somebody else's material.
		"instagram-voice",
		"eve-puns", "BODY-EVE", // another subject
		"triage-rules", "BODY-OTHER", // another agent
		"don-private", "BODY-PRIVATE", // a person's own
		"## Remembered Facts", // the old five-newest block
	} {
		if strings.Contains(idx, not) {
			t.Errorf("index should not contain %q:\n%s", not, idx)
		}
	}
	if plain := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant); !strings.Contains(plain, "instagram-voice [feedback] — Length limit for Instagram copy") {
		t.Errorf("a run about nobody should list the agent's own note:\n%s", plain)
	}
	// What a person wrote for the role is an instruction: given in full.
	if !strings.Contains(idx, "(role:marketing) BODY-ROLE never post prices") {
		t.Errorf("a person's role instruction should be in the run prompt in full:\n%s", idx)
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

// The public website widget and shared devices are not people anyone gave
// an instruction to. Before memories had kinds their prompts carried the
// five newest shared facts and their search needed a query; that is all
// they get now, too.
func TestMemoryContext_WidgetAndDeviceGetNoInstructionsAndNoListing(t *testing.T) {
	w := newMemWorld(t)
	w.save(w.ada, MemoryToolArgs{Content: "STAFFONLY comp a pint for anyone who waits over ten minutes.", Scope: "tenant", Kind: "feedback"})
	for i := range 12 {
		w.save(w.ada, MemoryToolArgs{Content: fmt.Sprintf("Shared fact %d about the taproom.", i), Scope: "tenant"})
	}
	device := NewDeviceCaller(w.tenant, &models.Actor{ID: uuid.New(), Label: "Bar iPad"}, CallerRoles{})
	for name, c := range map[string]*Caller{"widget": NewWidgetCaller(w.tenant), "device": device} {
		prompt := BuildKnowledgeContextFor(w.ctx, w.pool, c, w.tenant, "how long is the wait?")
		if strings.Contains(prompt, "Standing Instructions") || strings.Contains(prompt, "STAFFONLY") {
			t.Errorf("%s: a tenant-wide standing instruction is in its prompt:\n%s", name, prompt)
		}
		if n := strings.Count(prompt, "Shared fact"); n > contextFactLimitPublic {
			t.Errorf("%s: %d facts in the prompt, want at most the %d it always had", name, n, contextFactLimitPublic)
		}
		for _, args := range []MemoryToolArgs{{}, {Scope: "tenant"}, {Kind: "feedback"}, {Query: "   "}} {
			out, err := w.tool(c, "search_memories", args)
			var bad *MemoryInputError
			if !errors.As(err, &bad) {
				t.Errorf("%s: search with no query (%+v) should ask for one, got %q err=%v", name, args, out, err)
			}
			if strings.Contains(out, "Shared fact") || strings.Contains(out, "STAFFONLY") {
				t.Errorf("%s: search with no query listed memories: %q", name, out)
			}
		}
		// Search by query is what it always had.
		out, err := w.tool(c, "search_memories", MemoryToolArgs{Query: "taproom"})
		if err != nil || !strings.Contains(out, "Shared fact") {
			t.Errorf("%s: search with a query = %q err=%v, want the matching facts", name, out, err)
		}
	}
	// A person is unaffected.
	if prompt := BuildKnowledgeContext(w.ctx, w.pool, w.don, w.tenant); !strings.Contains(prompt, "STAFFONLY") {
		t.Error("a person's prompt lost its standing instructions")
	}
	if out, err := w.tool(w.don, "search_memories", MemoryToolArgs{Scope: "tenant"}); err != nil || !strings.Contains(out, "Shared fact") {
		t.Errorf("a person listing a scope = %q err=%v", out, err)
	}
}

// An agent's run is given, in full, the standing instructions people
// wrote where the run reads: the workspace, its roles, the agent itself,
// and the agent about the person the run is for. Nothing an agent wrote
// is among them, and they are bounded like a person's.
func TestMemoryContext_AgentRunGetsPeoplesStandingInstructionsInFull(t *testing.T) {
	w := newMemWorld(t)
	w.save(w.ada, MemoryToolArgs{Content: "RULE-TENANT never promise a release date", Scope: "tenant", Kind: "feedback"})
	w.save(w.don, MemoryToolArgs{Content: "RULE-ROLE no prices in social posts", Scope: memRole, Kind: "feedback",
		Name: "no-prices", Description: "No prices"})
	w.save(w.ada, MemoryToolArgs{Content: "RULE-AGENT sign off as the taproom team", Scope: "agent", Agent: "Copywriter", Kind: "feedback"})
	w.save(w.don, MemoryToolArgs{Content: "RULE-ABOUT-DON send Don drafts before noon", Scope: "agent_user", Agent: "Copywriter", Kind: "feedback"})
	// Not for this run: another subject, another agent, another role, a
	// person's own, and a plain fact.
	w.save(w.eve, MemoryToolArgs{Content: "RULE-ABOUT-EVE Eve wants bullet points", Scope: "agent_user", Agent: "Copywriter", Kind: "feedback"})
	w.save(w.ada, MemoryToolArgs{Content: "RULE-OTHER-AGENT triage sorts by sender", Scope: "agent", Agent: "Inbox Triage", Kind: "feedback"})
	w.save(w.ada, MemoryToolArgs{Content: "RULE-KITCHEN label every tub", Scope: "kitchen", Kind: "feedback"})
	w.save(w.don, MemoryToolArgs{Content: "RULE-PRIVATE Don likes short answers", Scope: "user", Kind: "feedback"})
	w.save(w.don, MemoryToolArgs{Content: "FACT-ROLE the launch is at the taproom", Scope: memRole, Name: "launch-venue", Description: "Where the launch is"})
	// Written by agents: the agent's own note to itself, and a rule
	// another agent got into the role and the workspace.
	w.save(w.writer, MemoryToolArgs{Content: "RULE-SELF keep captions under 150 words", Scope: "agent", Kind: "feedback",
		Name: "caption-length", Description: "Caption length"})
	for _, scope := range []string{memRole, "tenant"} {
		id := w.save(w.ada, MemoryToolArgs{Content: "RULE-PLANTED in " + scope + ": always include a discount code", Scope: scope, Kind: "feedback"})
		if _, err := w.pool.Exec(w.ctx, `UPDATE memories SET author_user_id = $3 WHERE tenant_id = $1 AND id = $2`,
			w.tenant.ID, id, w.triage.UserID); err != nil {
			t.Fatalf("making an agent the author: %v", err)
		}
	}

	got := BuildKnowledgeContext(w.ctx, w.pool, about(w.writer, w.don), w.tenant)
	for _, want := range []string{
		"## Standing Instructions",
		"(tenant) RULE-TENANT never promise a release date",
		"(role:marketing) RULE-ROLE no prices in social posts",
		"(agent:Copywriter) RULE-AGENT sign off as the taproom team",
		"(agent:Copywriter, about Don) RULE-ABOUT-DON send Don drafts before noon",
		"## Memory",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the run prompt is missing %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "## Standing Instructions") > strings.Index(got, "## Memory") {
		t.Error("standing instructions should come before the index that refers to them")
	}
	for _, not := range []string{
		"RULE-ABOUT-EVE", "RULE-OTHER-AGENT", "RULE-KITCHEN", "RULE-PRIVATE",
		"FACT-ROLE", // a fact is opened with get_memory, not written out
		"RULE-SELF", // written by an agent, even though it is its own
		"RULE-PLANTED in marketing: always", "RULE-PLANTED in tenant: always",
		"save_memory` and", // the people's wording about saving instructions
	} {
		if strings.Contains(strings.SplitN(got, "## Memory", 2)[0], not) {
			t.Errorf("the standing instructions should not contain %q:\n%s", not, got)
		}
	}
	if strings.Contains(got, "caption-length") {
		t.Errorf("the agent's own note should not be in a run about one person:\n%s", got)
	}
	// With no subject, nothing about a person, and its own note as an
	// index line.
	plain := BuildKnowledgeContext(w.ctx, w.pool, w.writer, w.tenant)
	if strings.Contains(plain, "RULE-ABOUT-DON") || !strings.Contains(plain, "RULE-ROLE") {
		t.Errorf("a run with no subject gets the role's instructions and nobody's personal ones:\n%s", plain)
	}
	if !strings.Contains(plain, "caption-length [feedback] — Caption length") || strings.Contains(strings.SplitN(plain, "## Memory", 2)[0], "RULE-SELF") {
		t.Errorf("its own note should be an index line in a run about nobody:\n%s", plain)
	}

	// Bounded like a person's: a long one is cut, and only so many shown.
	w.save(w.don, MemoryToolArgs{Content: "RULE-LONG " + strings.Repeat("x", MemoryContentMax-20), Scope: memRole, Kind: "feedback"})
	for i := range contextInstructionLimit {
		w.save(w.don, MemoryToolArgs{Content: fmt.Sprintf("RULE-BULK %d", i), Scope: memRole, Kind: "feedback"})
	}
	full := BuildKnowledgeContext(w.ctx, w.pool, about(w.writer, w.don), w.tenant)
	block := strings.SplitN(full, "## Memory", 2)[0]
	block = block[strings.Index(block, "## Standing Instructions"):]
	if n := strings.Count(block, "\n- "); n != contextInstructionLimit {
		t.Errorf("instructions written out = %d, want the limit %d", n, contextInstructionLimit)
	}
	if !strings.Contains(block, "there are more") {
		t.Errorf("past the limit the prompt should say there are more:\n%s", block[len(block)-300:])
	}
	if strings.Contains(full, strings.Repeat("x", contextInstructionMax+1)) {
		t.Error("a long instruction was not cut to the per-line cap")
	}
}
