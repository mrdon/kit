package invoices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/services"
)

const whoamiBody = `{"data":{"principal":"prn_seller"},"meta":{"request_id":"req_1","replayed":false}}`

// oauthEnv is a tenant with the core connected, one seller, and the fake
// authorization server.
type oauthEnv struct {
	*testEnv
	as     *fakeAS
	tenant uuid.UUID
	slug   string
	seller uuid.UUID
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	e := newTestEnv(t)
	tenant := newTenant(t, e)
	seller := newUser(t, e, tenant.ID, "U_SELLER", "Test Seller")
	connect(t, e, tenant.ID, seller.ID, e.core.srv.URL, "inv_key_tenant_a", "", "")
	return &oauthEnv{testEnv: e, as: newFakeAS(t, e), tenant: tenant.ID, slug: tenant.Slug, seller: seller.ID}
}

func (o *oauthEnv) inv(userID uuid.UUID, slackID string) invocation {
	return invocation{TenantID: o.tenant, UserID: userID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: slackID, AgentLabel: AgentSlackChat, AgentKind: KindInteractive}}
}

func TestConnectStoresEncryptedTokensAndCallsAsTheUser(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	start, err := o.app.beginConnect(ctx, o.tenant, o.seller)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(start.AuthorizeURL, "client_id=https%3A%2F%2Fkit.example%2Foauth%2Finvoices%2Fclient.json") ||
		!strings.Contains(start.AuthorizeURL, "redirect_uri=https%3A%2F%2Fkit.example%2Foauth%2Finvoices%2Fcallback") {
		t.Fatalf("authorize URL = %s", start.AuthorizeURL)
	}
	if _, err := o.app.finishConnect(ctx, o.as.consent(start.AuthorizeURL), start.BrowserNonce); err != nil {
		t.Fatal(err)
	}
	row, err := o.app.loadUserToken(ctx, o.app.pool, o.tenant, o.seller, false)
	if err != nil || row == nil || !strings.HasPrefix(row.AccessToken, "inv_at_") || !strings.HasPrefix(row.RefreshToken, "inv_rt_") {
		t.Fatalf("row = %+v, %v", row, err)
	}
	var accessCol, refreshCol string
	if err := o.app.pool.QueryRow(ctx, `SELECT access_token, refresh_token FROM app_invoices_user_tokens
		WHERE tenant_id = $1 AND user_id = $2`, o.tenant, o.seller).Scan(&accessCol, &refreshCol); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(accessCol, "inv_at_") || strings.Contains(refreshCol, "inv_rt_") || accessCol == row.AccessToken {
		t.Fatal("tokens are stored in plaintext")
	}

	o.core.on("whoami", http.StatusOK, whoamiBody)
	if out := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil); out.Failed {
		t.Fatalf("whoami: %s", out.Text)
	}
	wantOAuthCall(t, lastCall(t, o.testEnv, "whoami"), row.AccessToken, "slack-chat")

	// MCP uses the same connection; the request id names the surface.
	inv := o.inv(o.seller, "U_SELLER")
	inv.Identity.AgentLabel = AgentMCP
	o.app.runTool(ctx, inv, "invoices_whoami", nil)
	wantOAuthCall(t, lastCall(t, o.testEnv, "whoami"), row.AccessToken, "mcp")
}

func TestCallbackRejections(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	other := newUser(t, o.testEnv, o.tenant, "U_OTHER", "Other Seller")
	wantRefused := func(name string, p callbackParams, nonce string) {
		t.Helper()
		var ce *connectError
		if _, err := o.app.finishConnect(ctx, p, nonce); !errors.As(err, &ce) {
			t.Fatalf("%s: err = %v, want a refusal", name, err)
		}
	}
	start, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	p := o.as.consent(start.AuthorizeURL)

	wantRefused("garbage state", callbackParams{Code: p.Code, State: "nope"}, start.BrowserNonce)
	wantRefused("unknown state", callbackParams{Code: p.Code, State: o.tenant.String() + "." + randomToken()}, start.BrowserNonce)
	swapped := p
	swapped.State = uuid.NewString() + p.State[36:]
	wantRefused("state moved to another tenant", swapped, start.BrowserNonce)

	// The other user's browser can't complete the seller's flow.
	otherStart, _ := o.app.beginConnect(ctx, o.tenant, other.ID)
	wantRefused("another browser", p, otherStart.BrowserNonce)
	// The flow is spent now: even the right browser can't replay it.
	wantRefused("replayed after refusal", p, start.BrowserNonce)

	start2, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	p2 := o.as.consent(start2.AuthorizeURL)
	bad := p2
	bad.Iss = "https://evil.example"
	wantRefused("issuer mix-up", bad, start2.BrowserNonce)

	start3, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	denied := callbackParams{State: o.as.consent(start3.AuthorizeURL).State, Iss: o.core.srv.URL,
		Error: "access_denied", ErrorDescription: "The user declined."}
	wantRefused("user declined", denied, start3.BrowserNonce)

	for _, u := range []uuid.UUID{o.seller, other.ID} {
		if row, _ := o.app.loadUserToken(ctx, o.app.pool, o.tenant, u, false); row != nil {
			t.Fatal("a refused callback stored tokens")
		}
	}
	if exchanges, _ := o.as.counts(); exchanges != 0 {
		t.Fatalf("refused callbacks reached the token endpoint %d times", exchanges)
	}

	// A good callback works once; the replay is refused and exchanges nothing.
	start4, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	good := o.as.consent(start4.AuthorizeURL)
	if _, err := o.app.finishConnect(ctx, good, start4.BrowserNonce); err != nil {
		t.Fatal(err)
	}
	wantRefused("replayed callback", good, start4.BrowserNonce)
	if exchanges, _ := o.as.counts(); exchanges != 1 {
		t.Fatalf("exchanges = %d, want 1", exchanges)
	}
}

func TestConnectionsAreTenantIsolated(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)

	// Another workspace with a user of the same Slack id, on the same core.
	tenantB := newTenant(t, o.testEnv)
	sellerB := newUser(t, o.testEnv, tenantB.ID, "U_SELLER", "Test Seller")
	connect(t, o.testEnv, tenantB.ID, sellerB.ID, o.core.srv.URL, "inv_key_tenant_b", "", "")
	if got, _ := o.app.loadUserToken(ctx, o.app.pool, tenantB.ID, o.seller, false); got != nil {
		t.Fatal("tenant B read tenant A's connection")
	}
	if ok, _ := o.app.hasUserToken(ctx, tenantB.ID, sellerB.ID, o.core.srv.URL); ok {
		t.Fatal("tenant B's user looks connected")
	}
	o.core.on("whoami", http.StatusOK, whoamiBody)
	invB := invocation{TenantID: tenantB.ID, UserID: sellerB.ID, Scope: SessionScope(uuid.New()),
		Identity: Identity{SlackUserID: "U_SELLER", AgentLabel: AgentSlackChat, AgentKind: KindInteractive}}
	o.app.runTool(ctx, invB, "invoices_whoami", nil)
	c := lastCall(t, o.testEnv, "whoami")
	if c.Header.Get("Authorization") != "Bearer inv_key_tenant_b" || strings.Contains(c.Header.Get("Authorization"), row.AccessToken) {
		t.Fatalf("tenant B's call used %q", c.Header.Get("Authorization"))
	}
}

// expireAccess makes the stored access token due for refresh.
func (o *oauthEnv) expireAccess(t *testing.T, userID uuid.UUID) {
	t.Helper()
	if _, err := o.app.pool.Exec(context.Background(), `UPDATE app_invoices_user_tokens SET access_expires_at = $3
		WHERE tenant_id = $1 AND user_id = $2`, o.tenant, userID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCallsRefreshOnce(t *testing.T) {
	o := newOAuthEnv(t)
	connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	o.expireAccess(t, o.seller)
	o.as.refreshDelay = 50 * time.Millisecond
	o.core.on("whoami", http.StatusOK, whoamiBody)

	var wg sync.WaitGroup
	outs := make([]outcome, 20)
	for i := range outs {
		wg.Go(func() {
			outs[i] = o.app.runTool(context.Background(), o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
		})
	}
	wg.Wait()
	for i, out := range outs {
		if out.Failed {
			t.Fatalf("call %d: %s", i, out.Text)
		}
	}
	if _, refreshes := o.as.counts(); refreshes != 1 {
		t.Fatalf("refreshes = %d, want exactly 1", refreshes)
	}
	row, _ := o.app.loadUserToken(context.Background(), o.app.pool, o.tenant, o.seller, false)
	for _, c := range o.core.callsTo("whoami") {
		if c.Header.Get("Authorization") != "Bearer "+row.AccessToken {
			t.Fatal("a call used a token other than the one refresh produced")
		}
	}
}

func TestRejectedTokenRefreshesOnceAndRetries(t *testing.T) {
	o := newOAuthEnv(t)
	first := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	o.core.on("whoami", http.StatusUnauthorized, `{"error":{"code":"invalid_token","message":"expired","remedy":"reauthenticate"}}`)
	o.core.on("whoami", http.StatusOK, whoamiBody)
	if out := o.app.runTool(context.Background(), o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil); out.Failed {
		t.Fatalf("whoami: %s", out.Text)
	}
	calls := o.core.callsTo("whoami")
	if _, refreshes := o.as.counts(); refreshes != 1 || len(calls) != 2 ||
		calls[0].Header.Get("Authorization") != "Bearer "+first.AccessToken ||
		calls[1].Header.Get("Authorization") == calls[0].Header.Get("Authorization") {
		t.Fatalf("refreshes = %d, calls = %d", refreshes, len(calls))
	}
}

func TestDeadGrantAsksToReconnect(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	o.expireAccess(t, o.seller)
	o.as.failRefresh = true
	o.core.on("whoami", http.StatusOK, whoamiBody)

	out := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
	if !out.Failed || !strings.Contains(out.Text, "connection has ended") ||
		!strings.Contains(out.Text, "https://kit.example/"+o.slug+"/apps/invoices/connect") {
		t.Fatalf("text = %s", out.Text)
	}
	if len(o.core.callsTo("whoami")) != 0 {
		t.Fatal("a call went out without a live connection")
	}
	if row, _ := o.app.loadUserToken(ctx, o.app.pool, o.tenant, o.seller, false); row != nil {
		t.Fatal("the dead connection was kept")
	}
	// Next time the person is simply unconnected: the fallback applies.
	o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
	if c := lastCall(t, o.testEnv, "whoami"); c.Header.Get(headerActingUser) != "U_SELLER" {
		t.Fatalf("fallback not asserted: %v", c.Header)
	}
}

func TestDisconnectRevokesAtTheCore(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	out := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), toolDisconnect, nil)
	if out.Failed || !strings.Contains(out.Text, "revoked") {
		t.Fatalf("disconnect: %s", out.Text)
	}
	if len(o.as.revoked) != 1 || o.as.revoked[0] != row.RefreshToken {
		t.Fatalf("revoked = %v, want the refresh token", len(o.as.revoked))
	}
	if got, _ := o.app.loadUserToken(ctx, o.app.pool, o.tenant, o.seller, false); got != nil {
		t.Fatal("connection kept after disconnect")
	}
	if out := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), toolDisconnect, nil); !strings.Contains(out.Text, "nothing to disconnect") {
		t.Fatalf("second disconnect: %s", out.Text)
	}
	// Reconnecting revokes the session it replaces.
	first := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	if o.as.revoked[len(o.as.revoked)-1] != first.RefreshToken {
		t.Fatal("reconnecting left the old session alive at the core")
	}
}

func TestFallbackRules(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	o.core.on("whoami", http.StatusOK, whoamiBody)

	// Not connected, fallback allowed (the default): asserted.
	o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
	if c := lastCall(t, o.testEnv, "whoami"); c.Header.Get("Authorization") != "Bearer inv_key_tenant_a" ||
		c.Header.Get(headerActingUser) != "U_SELLER" || c.Header.Get(headerAgent) != AgentSlackChat {
		t.Fatalf("fallback headers: %v", c.Header)
	}
	// Fallback off: nothing is sent, the person gets their link.
	setAllowAsserted(t, o.testEnv, o.tenant, "no")
	n := len(o.core.callsTo("whoami"))
	out := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
	if !out.Failed || !strings.Contains(out.Text, "requires it") ||
		!strings.Contains(out.Text, "https://kit.example/"+o.slug+"/apps/invoices/connect") || len(o.core.callsTo("whoami")) != n {
		t.Fatalf("assertion off: %s", out.Text)
	}
	status := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), toolConnect, nil)
	if status.Failed || !strings.Contains(status.Text, "not connected") || !strings.Contains(status.Text, "/apps/invoices/connect") {
		t.Fatalf("connect tool: %s", status.Text)
	}
	// Connected: OAuth, whatever the switch says.
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil)
	wantOAuthCall(t, lastCall(t, o.testEnv, "whoami"), row.AccessToken, "slack-chat")
	if s := o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), toolConnect, nil); !strings.Contains(s.Text, "is connected") {
		t.Fatalf("connect tool when connected: %s", s.Text)
	}
	// No Kit user (a device): never acts.
	if out := o.app.runTool(ctx, o.inv(uuid.Nil, ""), "invoices_whoami", nil); !out.Failed {
		t.Fatalf("device caller: %s", out.Text)
	}
}

func TestNoTokenOrCodeIsLogged(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	o := newOAuthEnv(t)
	ctx := context.Background()
	var secrets []string
	start, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	p := o.as.consent(start.AuthorizeURL)
	secrets = append(secrets, p.Code, start.BrowserNonce, p.State)
	if _, err := o.app.finishConnect(ctx, p, "wrong-browser"); err == nil {
		t.Fatal("wrong browser accepted")
	}
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	secrets = append(secrets, row.AccessToken, row.RefreshToken)
	o.core.on("whoami", http.StatusUnauthorized, `{"error":{"code":"invalid_token","message":"expired"}}`)
	o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil) // refresh, then 401 again
	o.as.failRefresh = true
	o.expireAccess(t, o.seller)
	o.app.runTool(ctx, o.inv(o.seller, "U_SELLER"), "invoices_whoami", nil) // dead grant

	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	if !strings.Contains(logged, "another browser") || !strings.Contains(logged, "must reconnect") {
		t.Fatalf("expected the refusals to be logged:\n%s", logged)
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(logged, s) {
			t.Fatalf("a secret reached the log:\n%s", logged)
		}
	}
	for _, prefix := range []string{"inv_at_", "inv_rt_", "inv_ac_"} {
		if strings.Contains(logged, prefix) {
			t.Fatalf("%s… reached the log:\n%s", prefix, logged)
		}
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestClientMetadataAndDevRegistration(t *testing.T) {
	o := newOAuthEnv(t)
	rec := httptest.NewRecorder()
	o.app.handleClientMetadata(rec, httptest.NewRequest(http.MethodGet, clientMetadataPath, nil))
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	uris, _ := doc["redirect_uris"].([]any)
	if doc["client_id"] != "https://kit.example/oauth/invoices/client.json" || len(uris) != 1 ||
		uris[0] != "https://kit.example/oauth/invoices/callback" || doc["token_endpoint_auth_method"] != "none" ||
		doc["client_name"] != "Kit" {
		t.Fatalf("metadata = %s", rec.Body)
	}
	// A Kit without https (local development) registers once through DCR.
	o.app.baseURL = "http://localhost:8488"
	ctx := context.Background()
	a, err := o.app.clientIDFor(ctx, o.tenant, o.core.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := o.app.clientIDFor(ctx, o.tenant, o.core.srv.URL)
	if !strings.HasPrefix(a, "dcr_") || a != b || o.as.registered != 1 {
		t.Fatalf("DCR ids %q %q, registrations %d", a, b, o.as.registered)
	}
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	if row.ClientID != a {
		t.Fatalf("connected as %q, want %q", row.ClientID, a)
	}
}

func TestCallbackHandler(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	start, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	p := o.as.consent(start.AuthorizeURL)
	target := callbackPath + "?code=" + p.Code + "&state=" + p.State + "&iss=" + o.core.srv.URL

	rec := httptest.NewRecorder()
	o.app.handleCallback(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "another browser") {
		t.Fatalf("no cookie: %d %s", rec.Code, rec.Body)
	}
	start2, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	p2 := o.as.consent(start2.AuthorizeURL)
	req := httptest.NewRequest(http.MethodGet, callbackPath+"?code="+p2.Code+"&state="+p2.State+"&iss="+
		url.QueryEscape(o.core.srv.URL), nil)
	req.AddCookie(&http.Cookie{Name: flowCookie, Value: start2.BrowserNonce})
	rec = httptest.NewRecorder()
	o.app.handleCallback(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Invoicing connected") ||
		!strings.Contains(rec.Body.String(), "/"+o.slug+"/web/") || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
}

func TestConnectHandlerRedirectsWithBoundCookie(t *testing.T) {
	o := newOAuthEnv(t)
	mux := http.NewServeMux()
	inject := func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := &services.Caller{Kind: services.CallerUser, TenantID: o.tenant, UserID: o.seller, Identity: "U_SELLER"}
			next(w, r.WithContext(auth.WithCaller(r.Context(), c)))
		})
	}
	mux.Handle("GET /{slug}/apps/invoices/connect", auth.TenantFromPath(o.app.pool)(inject(o.app.handleConnect)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+o.slug+"/apps/invoices/connect", nil))
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), o.core.srv.URL+"/oauth/authorize?") {
		t.Fatalf("connect: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != flowCookie || cookies[0].Path != flowCookiePath || !cookies[0].HttpOnly ||
		!cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v", cookies)
	}
	// The browser that holds the cookie completes it.
	p := o.as.consent(rec.Header().Get("Location"))
	if _, err := o.app.finishConnect(context.Background(), p, cookies[0].Value); err != nil {
		t.Fatal(err)
	}
}
