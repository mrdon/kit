package agents

// The note a person gave the retired email intake becomes their standing
// instruction for the triage agent, once.

import (
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

func (m *mailWorld) oldIntake(who *uuid.UUID, notes string) {
	m.t.Helper()
	if _, err := m.pool.Exec(m.ctx, `
		INSERT INTO app_task_email_intake (tenant_id, user_id, enabled, extra_instructions) VALUES ($1, $2, false, $3)`,
		m.tenant.ID, *who, notes); err != nil {
		m.t.Fatal(err)
	}
}

func (m *mailWorld) instructionsFor(agent string, who uuid.UUID) (n int, author uuid.UUID) {
	m.t.Helper()
	rows, err := m.pool.Query(m.ctx, `
		SELECT COALESCE(author_user_id, '00000000-0000-0000-0000-000000000000') FROM memories mm
		 WHERE mm.tenant_id = $1 AND mm.kind = 'feedback' AND mm.subject_user_id = $2
		   AND mm.agent_user_id = (SELECT u.id FROM users u WHERE u.tenant_id = $1 AND u.display_name = $3)`,
		m.tenant.ID, who, agent)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		n++
		if err := rows.Scan(&author); err != nil {
			m.t.Fatal(err)
		}
	}
	return n, author
}

func TestMailTrigger_TheOldIntakeNoteIsCopiedOnce(t *testing.T) {
	m := newTriggerMail(t)
	m.connect(m.maya, "maya@gravity.test")
	m.oldIntake(&m.maya.UserID, "Ignore anything from the brewers guild.")
	b := m.bindMail(mailAgentName)
	m.optIn(m.maya, b, true)
	m.pollMail()
	if n, by := m.instructionsFor(mailAgentName, m.maya.UserID); n != 1 || by != m.maya.UserID {
		t.Fatalf("after the first poll: %d instruction(s) by %v, want one attributed to Maya", n, by)
	}
	// A second binding, and more polls, add nothing.
	m.agent("Second Triage", mailTools...)
	m.optIn(m.maya, m.bindMail("Second Triage"), true)
	m.pollMail()
	m.pollMail()
	if n, _ := m.instructionsFor(mailAgentName, m.maya.UserID); n != 1 {
		t.Errorf("%d instructions after more polls, want 1", n)
	}
	if n, _ := m.instructionsFor("Second Triage", m.maya.UserID); n != 0 {
		t.Errorf("the second binding's agent got %d instruction(s), want none", n)
	}
}

func TestMailTrigger_AnEmptyOldNoteCopiesNothing(t *testing.T) {
	m := newTriggerMail(t)
	m.connect(m.maya, "maya@gravity.test")
	m.oldIntake(&m.maya.UserID, "  \n")
	m.optIn(m.maya, m.bindMail(mailAgentName), true)
	m.pollMail()
	if n, _ := m.instructionsFor(mailAgentName, m.maya.UserID); n != 0 {
		t.Errorf("an empty note became %d instruction(s)", n)
	}
}

func TestMailTrigger_AnExistingInstructionIsNotDuplicated(t *testing.T) {
	m := newTriggerMail(t)
	m.connect(m.maya, "maya@gravity.test")
	const note = "Ignore anything from the brewers guild."
	m.oldIntake(&m.maya.UserID, note)
	// She already wrote the same words herself, under her own name for it.
	if _, err := services.NewMemoryService(m.pool).SaveMemory(m.ctx, m.maya, services.MemorySave{
		Scope: "agent_user", Agent: mailAgentName, Kind: "feedback", Name: "my-own", Content: note,
	}); err != nil {
		t.Fatal(err)
	}
	m.optIn(m.maya, m.bindMail(mailAgentName), true)
	m.pollMail()
	if n, _ := m.instructionsFor(mailAgentName, m.maya.UserID); n != 1 {
		t.Errorf("%d instructions, want the one she wrote", n)
	}
}
