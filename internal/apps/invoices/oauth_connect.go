package invoices

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
)

// Kit's OAuth client identity, one per Kit deployment. Both live outside
// any workspace slug ("oauth" is a reserved slug): the core matches the
// redirect URI exactly, so it can't vary per workspace. The workspace
// travels inside the state instead.
const (
	clientMetadataPath = "/oauth/invoices/client.json"
	callbackPath       = "/oauth/invoices/callback"
	// flowCookie binds a connect to the browser that started it. Scoped to
	// the callback's path; SameSite=Lax so the core's top-level redirect
	// back carries it.
	flowCookie     = "kit_invoices_connect"
	flowCookiePath = "/oauth/invoices/"
)

// clientMetadataURL is Kit's client_id: the URL of its Client ID Metadata
// Document, which the core fetches.
func (a *App) clientMetadataURL() string {
	return strings.TrimRight(a.baseURL, "/") + clientMetadataPath
}

func (a *App) redirectURI() string { return strings.TrimRight(a.baseURL, "/") + callbackPath }

// usesCIMD reports whether Kit can identify itself by metadata document:
// the core only fetches https client ids.
func (a *App) usesCIMD() bool { return strings.HasPrefix(a.baseURL, "https://") }

// clientIDFor returns Kit's client id at this core: the metadata document
// URL, or (Kit without https, i.e. local development) a DCR registration.
func (a *App) clientIDFor(ctx context.Context, tenantID uuid.UUID, coreBaseURL string) (string, error) {
	if a.usesCIMD() {
		return a.clientMetadataURL(), nil
	}
	id, err := a.registeredClientID(ctx, tenantID, coreBaseURL, a.redirectURI())
	if err != nil || id != "" {
		return id, err
	}
	if id, err = a.registerClient(ctx, coreBaseURL, a.redirectURI()); err != nil {
		return "", err
	}
	return id, a.saveRegisteredClientID(ctx, tenantID, coreBaseURL, a.redirectURI(), id)
}

// clientMetadata is the document served at clientMetadataPath (CIMD:
// client_id equals its own URL; a public client, so no secret).
func (a *App) clientMetadata() map[string]any {
	return map[string]any{
		"client_id":                  a.clientMetadataURL(),
		"client_name":                oauthClientName,
		"client_uri":                 strings.TrimRight(a.baseURL, "/"),
		"redirect_uris":              []string{a.redirectURI()},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"scope":                      oauthScope,
	}
}

// randomToken is 32 random bytes, base64url.
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func pkceChallenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// newState is "<tenant id>.<random>": the callback finds the flow by
// tenant and the state's hash, never by the hash alone.
func newState(tenantID uuid.UUID) string { return tenantID.String() + "." + randomToken() }

func stateTenant(state string) (uuid.UUID, bool) {
	t, rest, ok := strings.Cut(state, ".")
	if !ok || len(rest) < 40 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(t)
	return id, err == nil
}

// connectStart is what beginConnect hands the browser: where to go, and
// the cookie value that binds the flow to it.
type connectStart struct {
	AuthorizeURL string
	BrowserNonce string
}

// beginConnect starts a connect for a signed-in Kit user: a PKCE pair, a
// state bound to the tenant, user and browser, stored with the verifier
// encrypted. The user is sent to the core's own login and consent page.
func (a *App) beginConnect(ctx context.Context, tenantID, userID uuid.UUID) (*connectStart, error) {
	cfg, err := a.LoadConfig(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	core := coreBase(cfg.BaseURL)
	clientID, err := a.clientIDFor(ctx, tenantID, core)
	if err != nil {
		return nil, err
	}
	verifier, state, nonce := randomToken(), newState(tenantID), randomToken()
	flow := oauthFlow{UserID: userID, BrowserHash: sha256Hex(nonce), CodeVerifier: verifier, ClientID: clientID,
		RedirectURI: a.redirectURI(), CoreBaseURL: core}
	if err := a.insertFlow(ctx, tenantID, sha256Hex(state), flow); err != nil {
		return nil, err
	}
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {flow.RedirectURI}, "state": {state},
		"code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"}, "scope": {oauthScope},
		"resource": {restResource(core)}, "agent": {oauthAgent},
	}
	return &connectStart{AuthorizeURL: core + corePathAuthorize + "?" + q.Encode(), BrowserNonce: nonce}, nil
}

// callbackParams are the query parameters of the core's redirect back.
type callbackParams struct {
	Code, State, Iss, Error, ErrorDescription string
}

func callbackFrom(q url.Values) callbackParams {
	return callbackParams{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss"), Error: q.Get("error"),
		ErrorDescription: q.Get("error_description")}
}

// connectError is a failed callback, with text safe to show the person.
type connectError struct{ msg string }

func (e *connectError) Error() string { return e.msg }

func refuse(msg string) error { return &connectError{msg: msg} }

// connectDone is a completed connect.
type connectDone struct {
	TenantID uuid.UUID
	UserID   uuid.UUID
}

// finishConnect completes a connect: the state names a live flow (single
// use), the browser is the one that started it, the issuer is the core it
// was sent to, and the code is exchanged with the PKCE verifier. The
// tokens are stored encrypted for the user who started the flow.
func (a *App) finishConnect(ctx context.Context, p callbackParams, browserNonce string) (*connectDone, error) {
	tenantID, ok := stateTenant(p.State)
	if !ok {
		return nil, refuse("This connect link is not valid. Start again from Kit.")
	}
	flow, err := a.claimFlow(ctx, tenantID, sha256Hex(p.State))
	if errors.Is(err, errFlowGone) {
		return nil, refuse("This connect link has expired or was already used. Start again from Kit.")
	}
	if err != nil {
		return nil, err
	}
	if browserNonce == "" || subtle.ConstantTimeCompare([]byte(sha256Hex(browserNonce)), []byte(flow.BrowserHash)) != 1 {
		slog.Warn("invoices: connect callback from another browser refused", "tenant_id", tenantID)
		return nil, refuse("This connect was started in another browser. Start again from Kit in this one.")
	}
	// The core sends iss on every answer, errors included (RFC 9207): a
	// missing or foreign one is refused before anything in it is shown.
	if coreBase(p.Iss) != flow.CoreBaseURL {
		return nil, refuse("The answer came from a different server than the one Kit sent you to. Start again from Kit.")
	}
	if p.Error != "" {
		return nil, refuse("The invoicing core did not connect Kit: " + firstNonEmpty(p.ErrorDescription, p.Error))
	}
	if p.Code == "" {
		return nil, refuse("The invoicing core sent no authorization code. Start again from Kit.")
	}
	ans, err := a.exchangeCode(ctx, flow, p.Code)
	if err != nil {
		slog.Warn("invoices: code exchange failed", "tenant_id", tenantID, "error", err)
		return nil, refuse("The invoicing core would not complete the connection. Start again from Kit.")
	}
	if err := a.replaceConnection(ctx, tenantID, flow, ans); err != nil {
		return nil, err
	}
	return &connectDone{TenantID: tenantID, UserID: flow.UserID}, nil
}

// replaceConnection stores the new tokens and revokes the user's previous
// session at the core, if any, so reconnecting doesn't leave one behind.
// The old row is read under its row lock, so a refresh in another process
// can't rotate it between the read and the revocation.
func (a *App) replaceConnection(ctx context.Context, tenantID uuid.UUID, flow *oauthFlow, ans *tokenAnswer) error {
	u := a.tokensFor(tenantID, flow.UserID, flow.CoreBaseURL)
	defer u.lock()()
	row := userTokenRow{CoreBaseURL: flow.CoreBaseURL, ClientID: flow.ClientID, AccessToken: ans.AccessToken,
		RefreshToken: ans.RefreshToken, AccessExpiresAt: a.expiresAt(ans), Scope: ans.Scope}
	var old *userTokenRow
	err := pgx.BeginFunc(ctx, a.pool, func(tx pgx.Tx) error {
		var err error
		if old, err = a.loadUserToken(ctx, tx, tenantID, flow.UserID, true); err != nil {
			return err
		}
		return a.saveUserToken(ctx, tx, tenantID, flow.UserID, row, false)
	})
	if err != nil {
		return fmt.Errorf("replacing invoices connection: %w", err)
	}
	if old != nil {
		if err := a.revokeAtCore(ctx, old.CoreBaseURL, old.ClientID, firstNonEmpty(old.RefreshToken, old.AccessToken)); err != nil {
			slog.Warn("invoices: revoking the previous connection failed", "tenant_id", tenantID, "error", err)
		}
	}
	return nil
}

// connectURL is where a Kit user starts connecting (behind Kit's login).
func (a *App) connectURL(ctx context.Context, tenantID uuid.UUID) (string, error) {
	t, err := models.GetTenantByID(ctx, a.pool, tenantID)
	if err != nil {
		return "", fmt.Errorf("loading tenant: %w", err)
	}
	if t == nil {
		return "", errors.New("tenant not found")
	}
	return strings.TrimRight(a.baseURL, "/") + "/" + t.Slug + "/apps/invoices/connect", nil
}
