package agents

import (
	"strings"
	"testing"
)

// The role whose people approve promo drafts is held by id. Held by name,
// a renamed role left the setting pointing at nothing: no drafts, and no
// word of why.
func TestCopywriter_KeepsWorkingWhenItsRoleIsRenamed(t *testing.T) {
	p := newPromoWorld(t)
	p.event("Trivia Night")
	p.copywriter()

	var roleID, stored any
	if err := p.pool.QueryRow(p.ctx, `
		SELECT c.role_id, r.id FROM app_event_promo_copywriter c
		JOIN roles r ON r.tenant_id = c.tenant_id AND r.name = $2
		WHERE c.tenant_id = $1`, p.tenant.ID, roleMarketing).Scan(&stored, &roleID); err != nil || stored == nil || stored != roleID {
		t.Fatalf("the setting should hold the role's id: stored %v, role %v (%v)", stored, roleID, err)
	}
	if _, err := p.pool.Exec(p.ctx, `UPDATE roles SET name = 'promotions' WHERE tenant_id = $1 AND name = $2`,
		p.tenant.ID, roleMarketing); err != nil {
		t.Fatal(err)
	}
	out, isErr := p.appMCP("events", p.admin, "events_promo_copywriter", map[string]any{})
	if isErr || !strings.Contains(out, "approval by the promotions role") {
		t.Errorf("after the rename the setting reads %q, want it to name the role as it is now", out)
	}
	if n := p.sync(); n != 1 {
		t.Fatalf("after the rename the sync opened %d task(s), want the due item's draft (1)", n)
	}
	var taskRole string
	if err := p.pool.QueryRow(p.ctx, `
		SELECT r.name FROM app_tasks t
		JOIN scopes sc ON sc.id = t.scope_id AND sc.tenant_id = t.tenant_id
		JOIN roles r ON r.id = sc.role_id AND r.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1`, p.tenant.ID).Scan(&taskRole); err != nil || taskRole != "promotions" {
		t.Errorf("the draft task is in role %q (%v), want promotions", taskRole, err)
	}
}
