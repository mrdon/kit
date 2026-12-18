package invoices

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeAS is the core's OAuth authorization server, faked: it checks what
// the real one checks (client, exact redirect, PKCE S256, resource, single
// use codes, rotating refresh tokens with reuse detection).
type fakeAS struct {
	t    *testing.T
	base string

	mu         sync.Mutex
	codes      map[string]*fakeCode
	refresh    map[string]*fakeRefresh // refresh token -> state
	revoked    []string
	exchanges  int
	refreshes  int
	registered int
	// refreshDelay widens the window for concurrent refreshes.
	refreshDelay time.Duration
	// failRefresh answers every refresh with invalid_grant.
	failRefresh bool
	expiresIn   int64
	// onRotate runs while a refresh request is in flight, before it is
	// answered.
	onRotate func()
}

type fakeCode struct {
	clientID, redirect, challenge, resource string
	used                                    bool
}

type fakeRefresh struct {
	family  string
	rotated bool
}

func newFakeAS(t *testing.T, e *testEnv) *fakeAS {
	t.Helper()
	as := &fakeAS{t: t, base: e.core.srv.URL, codes: map[string]*fakeCode{}, refresh: map[string]*fakeRefresh{},
		expiresIn: 3600}
	e.core.mu.Lock()
	e.core.oauth = http.HandlerFunc(as.serve)
	e.core.mu.Unlock()
	return as
}

// consent plays the user approving on the core's page: it validates the
// authorize URL Kit built and returns the redirect back to Kit.
func (as *fakeAS) consent(authorizeURL string) callbackParams {
	as.t.Helper()
	u, err := url.Parse(authorizeURL)
	if err != nil || u.Scheme+"://"+u.Host+u.Path != as.base+"/oauth/authorize" {
		as.t.Fatalf("authorize URL %q", authorizeURL)
	}
	q := u.Query()
	for k, want := range map[string]string{"response_type": "code", "code_challenge_method": "S256",
		"scope": "invoices offline_access", "resource": as.base + "/v1", "agent": "kit"} {
		if q.Get(k) != want {
			as.t.Fatalf("authorize %s = %q, want %q", k, q.Get(k), want)
		}
	}
	if len(q.Get("code_challenge")) != 43 || q.Get("state") == "" {
		as.t.Fatalf("authorize PKCE/state: %v", q)
	}
	code := "inv_ac_" + randomToken()
	as.mu.Lock()
	as.codes[code] = &fakeCode{clientID: q.Get("client_id"), redirect: q.Get("redirect_uri"),
		challenge: q.Get("code_challenge"), resource: q.Get("resource")}
	as.mu.Unlock()
	return callbackParams{Code: code, State: q.Get("state"), Iss: as.base}
}

func (as *fakeAS) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	switch r.URL.Path {
	case "/oauth/token":
		as.token(w, r.PostForm)
	case "/oauth/revoke":
		as.mu.Lock()
		as.revoked = append(as.revoked, r.PostForm.Get("token"))
		as.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case "/oauth/register":
		as.mu.Lock()
		as.registered++
		as.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"client_id": "dcr_" + uuid.NewString()})
	default:
		http.NotFound(w, r)
	}
}

func oauthErr(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": "fake: " + code})
}

func (as *fakeAS) token(w http.ResponseWriter, f url.Values) {
	if f.Get("resource") != as.base+"/v1" {
		oauthErr(w, "invalid_target")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		as.exchange(w, f)
	case "refresh_token":
		as.rotate(w, f)
	default:
		oauthErr(w, "unsupported_grant_type")
	}
}

func (as *fakeAS) exchange(w http.ResponseWriter, f url.Values) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.exchanges++
	c := as.codes[f.Get("code")]
	sum := sha256.Sum256([]byte(f.Get("code_verifier")))
	switch {
	case c == nil || c.used || c.clientID != f.Get("client_id"):
		oauthErr(w, "invalid_grant")
		return
	case c.redirect != f.Get("redirect_uri") || base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge:
		oauthErr(w, "invalid_grant")
		return
	}
	c.used = true
	as.issue(w, uuid.NewString())
}

func (as *fakeAS) rotate(w http.ResponseWriter, f url.Values) {
	time.Sleep(as.refreshDelay)
	if as.onRotate != nil {
		as.onRotate()
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	as.refreshes++
	rt := as.refresh[f.Get("refresh_token")]
	switch {
	case as.failRefresh || rt == nil:
		oauthErr(w, "invalid_grant")
		return
	case rt.rotated:
		oauthErr(w, "invalid_grant") // reuse: the real core revokes the family
		return
	}
	rt.rotated = true
	as.issue(w, rt.family)
}

// issue writes a token response (as.mu held).
func (as *fakeAS) issue(w http.ResponseWriter, family string) {
	access, refresh := "inv_at_"+randomToken(), "inv_rt_"+randomToken()
	as.refresh[refresh] = &fakeRefresh{family: family}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": access, "refresh_token": refresh,
		"token_type": "Bearer", "expires_in": as.expiresIn, "scope": "invoices offline_access"})
}

func (as *fakeAS) counts() (exchanges, refreshes int) {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.exchanges, as.refreshes
}

// connectUser runs a full connect for user and returns the stored row.
func connectUser(t *testing.T, e *testEnv, as *fakeAS, tenantID, userID uuid.UUID) *userTokenRow {
	t.Helper()
	ctx := context.Background()
	start, err := e.app.beginConnect(ctx, tenantID, userID)
	if err != nil {
		t.Fatalf("begin connect: %v", err)
	}
	if _, err := e.app.finishConnect(ctx, as.consent(start.AuthorizeURL), start.BrowserNonce); err != nil {
		t.Fatalf("finish connect: %v", err)
	}
	row, err := e.app.loadUserToken(ctx, e.app.pool, tenantID, userID, false)
	if err != nil || row == nil {
		t.Fatalf("stored connection: %v %v", row, err)
	}
	return row
}

// setAllowAsserted flips the tenant's fallback switch.
func setAllowAsserted(t *testing.T, e *testEnv, tenantID uuid.UUID, v string) {
	t.Helper()
	_, err := e.app.pool.Exec(context.Background(), `UPDATE integrations SET config = config || jsonb_build_object('allow_asserted_identity', $2::text)
		WHERE tenant_id = $1 AND provider = $3 AND user_id IS NULL`, tenantID, v, Provider)
	if err != nil {
		t.Fatal(err)
	}
}

func lastCall(t *testing.T, e *testEnv, op string) coreCall {
	t.Helper()
	calls := e.core.callsTo(op)
	if len(calls) == 0 {
		t.Fatalf("no %s call reached the core", op)
	}
	return calls[len(calls)-1]
}

func wantOAuthCall(t *testing.T, c coreCall, access, surface string) {
	t.Helper()
	if c.Header.Get("Authorization") != "Bearer "+access {
		t.Fatalf("Authorization = %q, want the user's access token", c.Header.Get("Authorization"))
	}
	for _, h := range []string{headerActingProvider, headerActingUser, headerAgent, headerAgentKind} {
		if c.Header.Get(h) != "" {
			t.Fatalf("%s sent with an OAuth token: %q", h, c.Header.Get(h))
		}
	}
	if !strings.HasPrefix(c.Header.Get(headerRequestID), "kit."+surface+".") {
		t.Fatalf("request id %q does not name %s", c.Header.Get(headerRequestID), surface)
	}
}
