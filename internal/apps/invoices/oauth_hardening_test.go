package invoices

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestCallbackRequiresTheCoresIssuer(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()

	start, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	noIss := o.as.consent(start.AuthorizeURL)
	noIss.Iss = ""
	var ce *connectError
	if _, err := o.app.finishConnect(ctx, noIss, start.BrowserNonce); !errors.As(err, &ce) {
		t.Fatalf("callback without iss: err = %v, want a refusal", err)
	}

	// An error from a foreign issuer is refused without showing its text.
	start2, _ := o.app.beginConnect(ctx, o.tenant, o.seller)
	foreign := callbackParams{State: o.as.consent(start2.AuthorizeURL).State, Iss: "https://evil.example",
		Error: "access_denied", ErrorDescription: "Call 555-0100 to restore your account"}
	_, err := o.app.finishConnect(ctx, foreign, start2.BrowserNonce)
	if !errors.As(err, &ce) || strings.Contains(ce.msg, "555-0100") {
		t.Fatalf("foreign error: err = %v", err)
	}
	if exchanges, _ := o.as.counts(); exchanges != 0 {
		t.Fatalf("exchanges = %d, want 0", exchanges)
	}
}

func TestRefreshIsSavedWhenTheCallerGivesUp(t *testing.T) {
	o := newOAuthEnv(t)
	connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	o.expireAccess(t, o.seller)

	// The caller's context ends while the core is rotating the token.
	ctx, cancel := context.WithCancel(context.Background())
	o.as.onRotate = cancel
	_, _ = o.app.tokensFor(o.tenant, o.seller, o.core.srv.URL).AccessToken(ctx, "")

	row, err := o.app.loadUserToken(context.Background(), o.app.pool, o.tenant, o.seller, false)
	if err != nil || row == nil {
		t.Fatalf("connection lost: %v", err)
	}
	o.as.mu.Lock()
	stored := o.as.refresh[row.RefreshToken]
	o.as.mu.Unlock()
	if stored == nil || stored.rotated {
		t.Fatal("Kit kept a refresh token the core already rotated; the next refresh would revoke the session")
	}
	if row.Scope != "invoices offline_access" {
		t.Fatalf("scope = %q", row.Scope)
	}
}

func TestNoRefreshTokenKeepsAccessUntilExpiry(t *testing.T) {
	o := newOAuthEnv(t)
	ctx := context.Background()
	row := connectUser(t, o.testEnv, o.as, o.tenant, o.seller)
	// Inside the refresh margin but not expired, and nothing to refresh with.
	if _, err := o.app.pool.Exec(ctx, `UPDATE app_invoices_user_tokens SET refresh_token = '', access_expires_at = $3
		WHERE tenant_id = $1 AND user_id = $2`, o.tenant, o.seller, time.Now().Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	src := o.app.tokensFor(o.tenant, o.seller, o.core.srv.URL)
	if got, err := src.AccessToken(ctx, ""); err != nil || got != row.AccessToken {
		t.Fatalf("live access token not used: %v", err)
	}
	if _, err := src.AccessToken(ctx, row.AccessToken); !errors.Is(err, ErrReconnect) {
		t.Fatalf("rejected with no refresh token: err = %v, want ErrReconnect", err)
	}
	if got, _ := o.app.loadUserToken(ctx, o.app.pool, o.tenant, o.seller, false); got != nil {
		t.Fatal("the dead connection was kept")
	}
}

func TestRequestIDFitsTheCoresPattern(t *testing.T) {
	core := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$`)
	for _, label := range []string{AgentSlackChat, AgentMCP, AgentScheduler, "", "kit/Ünïcode\r\nX-Evil: 1",
		strings.Repeat("x", 500)} {
		if id := requestID(label); !core.MatchString(id) {
			t.Errorf("requestID(%q) = %q, which the core would replace", label, id)
		}
	}
}
