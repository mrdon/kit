package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys/llmkeystest"
	"github.com/mrdon/kit/internal/testdb"
)

// Every way a request gets its tenant (the session cookie, a bearer token,
// MCP's context func, the /{slug}/ path) stamps that tenant's Anthropic
// key on the request context, so a handler's model calls use it. A tenant
// with no key is stamped "global", never left unstamped.
func TestRequestEntryPoints_StampTheTenantsAnthropicKey(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	enc := llmkeystest.Encryptor(t)
	llmkeystest.Configure(t, pool, enc)

	keyed, plain := twoTenants(t, ctx, pool)
	keyedUser := makeUser(t, ctx, pool, keyed.ID, "U_stamp_keyed")
	plainUser := makeUser(t, ctx, pool, plain.ID, "U_stamp_plain")
	llmkeystest.StoreKey(t, pool, enc, keyed.ID, keyedUser.ID, "sk-ant-fake-tenant-4242")
	signer := testSigner(t)

	var got anthropic.KeyInfo
	var stamped bool
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, stamped = anthropic.StampedKey(r.Context())
	})
	sessionCookie := func(tenantID, userID uuid.UUID, slug string) *http.Cookie {
		rec := httptest.NewRecorder()
		if err := signer.Issue(ctx, rec, pool, tenantID, userID, "/"+slug+"/"); err != nil {
			t.Fatal(err)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == SessionCookieName && c.Value != "" {
				return c
			}
		}
		t.Fatal("no session cookie issued")
		return nil
	}

	type tenantCase struct {
		name   string
		id     uuid.UUID
		slug   string
		userID uuid.UUID
		want   anthropic.KeyInfo
	}
	tenants := []tenantCase{
		{"tenant with its own key", keyed.ID, keyed.Slug, keyedUser.ID,
			anthropic.KeyInfo{Source: anthropic.KeySourceTenant, Suffix: "4242", TenantID: keyed.ID}},
		{"tenant without a key", plain.ID, plain.Slug, plainUser.ID,
			anthropic.KeyInfo{Source: anthropic.KeySourceGlobal}},
	}
	entryPoints := map[string]func(tc tenantCase){
		"session cookie middleware (console, PWA)": func(tc tenantCase) {
			req := httptest.NewRequest(http.MethodGet, "/"+tc.slug+"/api/me", nil)
			req.AddCookie(sessionCookie(tc.id, tc.userID, tc.slug))
			signer.Middleware(pool, next).ServeHTTP(httptest.NewRecorder(), req)
		},
		"bearer middleware": func(tc tenantCase) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/x", nil)
			req.Header.Set("Authorization", "Bearer "+issueAPIToken(t, ctx, pool, tc.id, tc.userID))
			BearerMiddleware(pool, next).ServeHTTP(httptest.NewRecorder(), req)
		},
		"MCP context func": func(tc tenantCase) {
			req := httptest.NewRequest(http.MethodPost, "/"+tc.slug+"/mcp", nil)
			req.Header.Set("Authorization", "Bearer "+issueAPIToken(t, ctx, pool, tc.id, tc.userID))
			got, stamped = anthropic.StampedKey(InjectCallerFromRequest(req.Context(), pool, req))
		},
		"tenant path middleware (routes with no caller)": func(tc tenantCase) {
			mux := http.NewServeMux()
			mux.Handle("GET /{slug}/public", TenantFromPath(pool)(next))
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/"+tc.slug+"/public", nil))
		},
	}
	for name, enter := range entryPoints {
		for _, tc := range tenants {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				got, stamped = anthropic.KeyInfo{}, false
				enter(tc)
				if !stamped {
					t.Fatal("the request context was not stamped")
				}
				if got != tc.want {
					t.Errorf("stamp = %+v, want %+v", got, tc.want)
				}
			})
		}
	}
}
