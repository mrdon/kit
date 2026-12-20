package llmkeys_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
)

// An approval token on the context is not enough to delete a key: anyone
// can mint one. The guard wants the token of a real card (see
// TestClearKey_... in internal/apps/anthropickey for the approved path and
// the near-miss forgeries).
func TestClear_RefusedWithoutApprovalAndWithAForgedToken(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	f.store(tenant, admin, keyA)
	integ, err := models.GetIntegration(f.ctx, f.pool, tenant, llmkeys.Provider, llmkeys.AuthType, nil)
	if err != nil || integ == nil {
		t.Fatalf("key should be stored: %v, %v", integ, err)
	}

	for name, ctx := range map[string]context.Context{"no token": f.ctx, "a forged token": forged(f.ctx)} {
		if _, err := llmkeys.Clear(ctx, f.pool, tenant, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
			t.Fatalf("Clear with %s: err = %v, want ErrClearNeedsApproval", name, err)
		}
		// The delete underneath is guarded too, whoever calls it.
		if err := models.DeleteIntegration(ctx, f.pool, tenant, integ.ID, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
			t.Fatalf("models.DeleteIntegration with %s: err = %v, want ErrClearNeedsApproval", name, err)
		}
	}
	// A real approval for another tenant's key is no approval for this one.
	other, _ := f.tenant()
	if _, err := llmkeys.Clear(f.approvedClear(other), f.pool, tenant, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("Clear with another tenant's approval: err = %v, want ErrClearNeedsApproval", err)
	}
	if got := f.keyUsed(tenant); got != keyA {
		t.Fatalf("key should be untouched, calls used %q", got)
	}
	// A card some caller wrote (not built by the gate) is no approval.
	if _, err := llmkeys.Clear(f.approvedClearBy(tenant, false), f.pool, tenant, admin, true); !errors.Is(err, llmkeys.ErrClearNeedsApproval) {
		t.Fatalf("Clear with a card the gate did not build: err = %v, want ErrClearNeedsApproval", err)
	}
	// This tenant's own approved card is what opens it.
	if removed, err := llmkeys.Clear(f.approvedClear(tenant), f.pool, tenant, admin, true); err != nil || !removed {
		t.Fatalf("approved Clear = %v, %v", removed, err)
	}
	if st, _ := llmkeys.GetStatus(f.ctx, f.pool, tenant); st.Source != anthropic.KeySourceGlobal {
		t.Errorf("status after clear = %+v", st)
	}
}

func TestRejectedKey_FailsTheCall_MarksTheKey_NotifiesAdminsOnce(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	other, otherAdmin := f.tenant()
	f.store(tenant, admin, keyA)
	f.store(other, otherAdmin, keyB)

	llmkeys.Configure(f.pool, f.enc)
	t.Cleanup(func() {
		llmkeys.Wait()
		anthropic.SetKeyRejectedHook(nil)
		anthropic.SetKeyAcceptedHook(nil)
	})
	var (
		mu      sync.Mutex
		notices []llmkeys.RejectedNotice
	)
	llmkeys.SetAdminNotifier(func(_ context.Context, n llmkeys.RejectedNotice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n)
	})
	told := func() []llmkeys.RejectedNotice {
		llmkeys.Wait()
		mu.Lock()
		defer mu.Unlock()
		return append([]llmkeys.RejectedNotice(nil), notices...)
	}
	call := func(id uuid.UUID) error {
		_, err := f.llm.CreateMessage(llmkeys.StampTenant(f.ctx, id), &anthropic.Request{Model: "m", MaxTokens: 1})
		return err
	}
	status := func() llmkeys.Status {
		llmkeys.Wait()
		st, err := llmkeys.GetStatus(f.ctx, f.pool, tenant)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		return st
	}

	// A 403 (say, a model the key may not use) fails the call but is not a
	// rejection: nothing is marked and nobody is told.
	f.api.setStatus(keyA, http.StatusForbidden)
	var rej *anthropic.KeyRejectedError
	if err := call(tenant); err == nil || errors.As(err, &rej) {
		t.Fatalf("403: err = %v, want a failure that is not a key rejection", err)
	}
	if st := status(); st.RejectedAt != "" || len(told()) != 0 {
		t.Fatalf("a 403 marked the key or told the admins: %+v, %+v", st, told())
	}

	// A 401 is: every call fails, nothing falls back, admins hear once.
	f.api.setStatus(keyA, http.StatusUnauthorized)
	for range 3 {
		if err := call(tenant); !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
	}
	if n := f.api.calls(globalKey); n != 0 {
		t.Fatalf("a rejected tenant key fell back to the global key (%d requests)", n)
	}
	want := llmkeys.RejectedNotice{TenantID: tenant, KeySuffix: "1111"}
	if got := told(); len(got) != 1 || got[0] != want {
		t.Fatalf("admins should be told once, for this tenant: %+v", got)
	}
	if st := status(); st.RejectedAt == "" || st.RejectedStatus != http.StatusUnauthorized {
		t.Errorf("status should record the rejection: %+v", st)
	}
	// Another Kit process, with nothing in memory, sees the mark and does
	// not tell the admins a second time.
	llmkeys.ResetForTest()
	llmkeys.Configure(f.pool, f.enc)
	llmkeys.SetAdminNotifier(func(_ context.Context, n llmkeys.RejectedNotice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n)
	})
	if err := call(tenant); !errors.As(err, &rej) {
		t.Fatalf("err = %v, want KeyRejectedError", err)
	}
	if got := told(); len(got) != 1 {
		t.Fatalf("a second process told the admins again: %+v", got)
	}
	// The other tenant is untouched.
	if got := f.keyUsed(other); got != keyB {
		t.Errorf("other tenant used %q", got)
	}
	if st, _ := llmkeys.GetStatus(f.ctx, f.pool, other); st.RejectedAt != "" {
		t.Errorf("other tenant was marked rejected: %+v", st)
	}

	// The same key starts working again (Anthropic had a bad moment, or it
	// was re-enabled): the first good call takes the mark off...
	f.api.setStatus(keyA, 0)
	if err := call(tenant); err != nil {
		t.Fatalf("the key works again: %v", err)
	}
	if st := status(); st.RejectedAt != "" || st.RejectedStatus != 0 || st.Suffix != "1111" {
		t.Fatalf("a working key should lose its rejected mark: %+v", st)
	}
	// ...so a real revocation later is a new notice.
	f.api.setStatus(keyA, http.StatusUnauthorized)
	if err := call(tenant); !errors.As(err, &rej) {
		t.Fatalf("err = %v, want KeyRejectedError", err)
	}
	if got := told(); len(got) != 2 || got[1] != want {
		t.Fatalf("a later rejection should tell the admins again: %+v", got)
	}
	if st := status(); st.RejectedAt == "" {
		t.Errorf("status should record the second rejection: %+v", st)
	}

	// Saving a working key clears the mark too.
	f.store(tenant, admin, keyA2)
	llmkeys.Invalidate(tenant)
	if st := status(); st.RejectedAt != "" || st.Suffix != "3333" {
		t.Errorf("status after replacing the key = %+v", st)
	}
	if got := f.keyUsed(tenant); got != keyA2 {
		t.Errorf("after replacing the key, calls used %q", got)
	}
}

// The model call that hits a rejected key is never held up by the
// bookkeeping: with a notifier that hangs, the call still returns at once.
func TestRejectedKey_NotifyingAdminsNeverBlocksTheCall(t *testing.T) {
	f := newFixture(t)
	tenant, admin := f.tenant()
	f.store(tenant, admin, keyA)
	llmkeys.Configure(f.pool, f.enc)
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		llmkeys.Wait()
		anthropic.SetKeyRejectedHook(nil)
		anthropic.SetKeyAcceptedHook(nil)
	})
	entered := make(chan struct{}, 1)
	llmkeys.SetAdminNotifier(func(ctx context.Context, _ llmkeys.RejectedNotice) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the notifier's context has no deadline")
		}
		entered <- struct{}{}
		<-release
	})
	f.api.setStatus(keyA, http.StatusUnauthorized)

	done := make(chan error, 1)
	go func() {
		_, err := f.llm.CreateMessage(llmkeys.StampTenant(f.ctx, tenant), &anthropic.Request{Model: "m", MaxTokens: 1})
		done <- err
	}()
	select {
	case err := <-done:
		var rej *anthropic.KeyRejectedError
		if !errors.As(err, &rej) {
			t.Fatalf("err = %v, want KeyRejectedError", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the model call waited on the admins' notice")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the admins were never notified")
	}
}
