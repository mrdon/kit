package tools

import (
	"testing"

	"github.com/mrdon/kit/internal/services"
)

// purge_kept_file is on the agent surface as a gated tool, for admins
// only: Registry.Execute turns a call into a decision card and runs the
// handler only with the approval token.
func TestPurgeFileToolIsGatedAndAdminOnly(t *testing.T) {
	find := func(isAdmin bool) *Def {
		r := &Registry{handlers: map[string]HandlerFunc{}}
		registerPurgeFileTool(r, isAdmin)
		for i := range r.defs {
			if r.defs[i].Name == services.PurgeFileTool.Name {
				return &r.defs[i]
			}
		}
		return nil
	}
	d := find(true)
	if d == nil || d.DefaultPolicy != PolicyGate || !d.AdminOnly {
		t.Fatalf("admin registry: %+v; want purge_kept_file gated and admin-only", d)
	}
	if find(false) != nil {
		t.Fatal("a non-admin's registry offers purge_kept_file")
	}
	for _, meta := range services.FileTools {
		if meta.Name == services.PurgeFileTool.Name {
			t.Fatal("purge_kept_file is in FileTools, where it would be registered ungated and offered to agents")
		}
	}
}
