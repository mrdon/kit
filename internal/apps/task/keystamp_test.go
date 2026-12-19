package task

import (
	"testing"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
)

// The categorizer and the resolution suggester run on goroutines started
// from a bare context, after the request that created the task has
// returned. Each puts the tenant's key stamp back itself.
func TestDetachedTaskGoroutines_UseTheTenantsKey(t *testing.T) {
	const tenantKey = "sk-ant-fake-tenant-7474"
	cases := []struct {
		name string
		run  func(t *testing.T, f *fixture, llm *anthropic.Client, tk Task)
	}{
		{"categorizer", func(t *testing.T, f *fixture, llm *anthropic.Client, tk Task) {
			runCategorizer(f.pool, llm, *f.caller(t, f.admin), tk)
		}},
		{"resolution suggester", func(t *testing.T, f *fixture, llm *anthropic.Client, tk Task) {
			runResolutionSuggester(f.pool, llm, *f.caller(t, f.admin), tk)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keyed, plain := newFixture(t), newFixture(t)
			enc := llmkeystest.Encryptor(t)
			llmkeystest.Configure(t, keyed.pool, enc)
			llmkeystest.StoreKey(t, keyed.pool, enc, keyed.tenant.ID, keyed.admin.ID, tenantKey)
			api := llmkeystest.NewAPI(t)
			api.Reply = "none"
			anthropic.ResetUnstampedCallSites()

			tc.run(t, keyed, api.Client(), Task{TenantID: keyed.tenant.ID, Title: "Order hops", Description: "For the fall IPA"})
			tc.run(t, plain, api.Client(), Task{TenantID: plain.tenant.ID, Title: "Order hops", Description: "For the fall IPA"})

			keys := api.Keys()
			if len(keys) != 2 {
				t.Fatalf("want one model call per tenant, saw %d", len(keys))
			}
			if keys[0] != tenantKey {
				t.Errorf("the tenant with a key was called with %q, want its own key", keys[0])
			}
			if keys[1] != llmkeystest.GlobalKey {
				t.Errorf("the tenant without a key was called with %q, want the global key", keys[1])
			}
			if sites := anthropic.UnstampedCallSites(); len(sites) != 0 {
				t.Errorf("unstamped model calls from: %v", sites)
			}
		})
	}
}
