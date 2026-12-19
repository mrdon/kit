package auth

import (
	"context"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
)

// tenantCtxKey holds the path-resolved tenant (distinct from the Caller's
// tenant, which comes from the session). Most handlers won't care about
// the difference, but AssertTenantMatch does.
type tenantCtxKeyType struct{}

var tenantCtxKey = tenantCtxKeyType{}

// TenantFromContext returns the tenant resolved from the URL path, or nil
// if no TenantFromPath middleware was run.
func TenantFromContext(ctx context.Context) *models.Tenant {
	t, _ := ctx.Value(tenantCtxKey).(*models.Tenant)
	return t
}

// TenantFromPath reads the {slug} path value, validates it, looks up the
// tenant, and injects it into the request context. Invalid or unknown
// slugs get a plain 404 — callers should not rely on different error
// codes to distinguish "reserved" from "not found" (enumeration defense).
func TenantFromPath(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slug := r.PathValue("slug")
			if !models.IsValidSlug(slug) {
				http.NotFound(w, r)
				return
			}
			tenant, err := models.GetTenantBySlug(r.Context(), pool, slug)
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if tenant == nil {
				http.NotFound(w, r)
				return
			}
			ctx := context.WithValue(r.Context(), tenantCtxKey, tenant)
			// Routes with no signed-in caller (the public widget chat, a
			// kiosk board) are still this tenant's work.
			ctx = llmkeys.StampTenant(ctx, tenant.ID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// AssertTenantMatch wraps a handler so it runs only when the session
// caller's tenant matches the path-resolved tenant. Assumes both
// TenantFromPath and SessionSigner.Middleware have run earlier in the
// chain (if not, behaves conservatively: 403).
//
// Page routes (tagged via PageRoute) and HTML navigations redirect to
// /{slug}/login so the user can re-authenticate into the correct
// workspace; API routes get a 403.
func AssertTenantMatch(signer *SessionSigner, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathTenant := TenantFromContext(r.Context())
		caller := CallerFromContext(r.Context())
		if pathTenant == nil || caller == nil || caller.TenantID != pathTenant.ID {
			if signer != nil {
				signer.Clear(w, "/")
				signer.Clear(w, "/"+r.PathValue("slug")+"/")
			}
			if !shouldRedirectToLogin(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			slug := r.PathValue("slug")
			loginURL := "/" + slug + "/login"
			if IsSafeReturnTo(r.URL.RequestURI(), slug) {
				loginURL += "?return_to=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, loginURL, http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}
