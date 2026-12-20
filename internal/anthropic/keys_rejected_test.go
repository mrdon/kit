package anthropic_test

// Rejected and refused tenant keys, hooks and key stamps; the rest of the
// key tests are in keys_test.go.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
)

// Only a 401 authentication_error means the key itself is dead.
func TestRejectedTenantKey_FailsAndNeverFallsBackToGlobal(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	api.setStatus(tenantAKey, http.StatusUnauthorized)
	var got []anthropic.KeyRejection
	anthropic.SetKeyRejectedHook(func(_ context.Context, r anthropic.KeyRejection) { got = append(got, r) })
	t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })

	tenant := uuid.New()
	_, err := c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req())
	var rej *anthropic.KeyRejectedError
	if !errors.As(err, &rej) {
		t.Fatalf("err = %v, want KeyRejectedError", err)
	}
	if rej.Key.TenantID != tenant || rej.Key.Suffix != "1111" || rej.API.StatusCode != http.StatusUnauthorized {
		t.Errorf("rejection = %+v", rej)
	}
	if anthropic.IsRateLimit(err) {
		t.Error("a rejection must not look like a rate limit (a retry loop would retry it)")
	}
	if strings.Contains(err.Error(), tenantAKey) {
		t.Error("the error leaked the key")
	}
	if api.calls(globalKey) != 0 {
		t.Fatalf("the call fell back to the global key: %v", api.seen)
	}
	if len(got) != 1 || got[0].Key.TenantID != tenant || got[0].Status != http.StatusUnauthorized {
		t.Errorf("hook calls = %+v, want one for this tenant", got)
	}
}

// A 403 (the key may not use this model) and a 401 that isn't an
// authentication_error fail the call but say nothing about the key.
func TestTenantKey_OtherRefusalsFailTheCallWithoutMarkingTheKey(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		errType string
	}{
		{"403 permission_error", http.StatusForbidden, ""},
		{"403 with no error body", http.StatusForbidden, "x\"}"},
		{"401 of another type", http.StatusUnauthorized, "some_proxy_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t)
			api.errType = tc.errType
			c := anthropic.NewClientAt(globalKey, api.srv.URL)
			api.setStatus(tenantAKey+" big-model", tc.status)
			hooked := false
			anthropic.SetKeyRejectedHook(func(context.Context, anthropic.KeyRejection) { hooked = true })
			t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })
			ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)

			_, err := c.CreateMessage(ctx, reqFor("big-model"))
			var rej *anthropic.KeyRejectedError
			var apiErr *anthropic.APIError
			if errors.As(err, &rej) || !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("err = %v, want a %d that is not a key rejection", err, tc.status)
			}
			if hooked {
				t.Error("the key was reported rejected")
			}
			if tc.status == http.StatusForbidden {
				var perm *anthropic.KeyPermissionError
				if !errors.As(err, &perm) || perm.Model != "big-model" || !strings.Contains(err.Error(), "1111") {
					t.Errorf("a 403 should say which key and model were refused: %v", err)
				}
			}
			if strings.Contains(err.Error(), tenantAKey) {
				t.Error("the error leaked the key")
			}
			if api.calls(globalKey) != 0 {
				t.Fatal("the call fell back to the global key")
			}
			// The key still works for what it is allowed to do.
			if _, err := c.CreateMessage(ctx, reqFor("small-model")); err != nil {
				t.Fatalf("the same key on another model: %v", err)
			}
		})
	}
}

// Every successful call on a tenant's key is reported, so a stale
// "rejected" mark can be cleared; calls on the global key are not.
func TestAcceptedHook_FiresForTenantKeysOnly(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	var got []anthropic.KeyInfo
	anthropic.SetKeyAcceptedHook(func(_ context.Context, k anthropic.KeyInfo) { got = append(got, k) })
	t.Cleanup(func() { anthropic.SetKeyAcceptedHook(nil) })
	tenant := uuid.New()

	if _, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req()); err != nil {
		t.Fatal(err)
	}
	api.setStatus(tenantAKey, http.StatusInternalServerError)
	_, _ = c.CreateMessage(anthropic.WithKey(context.Background(), tenant, tenantAKey), req())

	want := anthropic.KeyInfo{Source: anthropic.KeySourceTenant, Suffix: "1111", TenantID: tenant}
	if len(got) != 1 || got[0] != want {
		t.Errorf("accepted hook calls = %+v, want exactly %+v", got, want)
	}
}

func TestRejectedGlobalKey_IsAPlainAPIError(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	api.setStatus(globalKey, http.StatusUnauthorized)
	called := false
	anthropic.SetKeyRejectedHook(func(context.Context, anthropic.KeyRejection) { called = true })
	t.Cleanup(func() { anthropic.SetKeyRejectedHook(nil) })

	_, err := c.CreateMessage(anthropic.WithGlobalKey(context.Background()), req())
	var rej *anthropic.KeyRejectedError
	var apiErr *anthropic.APIError
	if errors.As(err, &rej) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v, want a plain 401 APIError", err)
	}
	if called {
		t.Error("the tenant hook fired for the global key")
	}
}

func TestCheckKey_UsesTheGivenKeyAgainstTheClientBaseURL(t *testing.T) {
	api := newFakeAPI(t)
	c := anthropic.NewClientAt(globalKey, api.srv.URL)
	if err := c.CheckKey(context.Background(), tenantAKey); err != nil {
		t.Fatalf("good key: %v", err)
	}
	api.setStatus(tenantBKey, http.StatusUnauthorized)
	err := c.CheckKey(context.Background(), tenantBKey)
	var apiErr *anthropic.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad key: err = %v, want a 401", err)
	}
	if api.calls(globalKey) != 0 {
		t.Errorf("CheckKey must not use the global key: %v", api.seen)
	}
}

func TestKeyStamp_NeverPrintsTheSecret(t *testing.T) {
	ctx := anthropic.WithKey(context.Background(), uuid.New(), tenantAKey)
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(f, ctx); strings.Contains(out, tenantAKey) {
			t.Errorf("%s of a stamped context leaked the key: %s", f, out)
		}
	}
	if anthropic.KeySuffix(tenantAKey) != "1111" || anthropic.KeySuffix("abc") != "" {
		t.Error("KeySuffix should be the last four characters, and empty for a too-short key")
	}
}
