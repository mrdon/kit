package sandbox

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/auth/opaquetoken"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/sandbox/proto"
	"github.com/mrdon/kit/internal/sandbox/runner"
	"github.com/mrdon/kit/internal/services"
)

func tryRegister(k *kit, token string) error {
	_, err := runner.Register(context.Background(), runner.RegisterOptions{
		StateDir: k.t.TempDir(), URL: k.url, Token: token, Version: "v0",
	})
	return err
}

func TestRegistrationTokenIsSingleUse(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	reg, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "once"})
	if err != nil {
		t.Fatal(err)
	}
	if !reg.ExpiresAt.After(time.Now().Add(50*time.Minute)) || reg.ExpiresAt.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("token expiry = %s, want about an hour out", reg.ExpiresAt)
	}
	if err := tryRegister(k, reg.Token); err != nil {
		t.Fatalf("first use: %v", err)
	}
	err = tryRegister(k, reg.Token)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("second use of a registration token = %v, want refusal", err)
	}
	runners, _ := k.svc.List(ctx, c)
	if len(runners) != 1 || runners[0].State != "offline" {
		t.Fatalf("after one registration and one refused: %+v", runners)
	}

	// Raced: of several redemptions at once, exactly one wins.
	reg, err = k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "raced"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 8 {
		wg.Go(func() {
			if tryRegister(k, reg.Token) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d of 8 concurrent redemptions succeeded, want exactly 1", wins)
	}
}

func TestRegistrationTokenRefusals(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()

	if err := tryRegister(k, "kitreg_"+strings.Repeat("0", 64)); err == nil {
		t.Error("an unknown token registered a runner")
	}

	// Expired.
	reg, _ := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "late"})
	if _, err := k.pool.Exec(ctx, `UPDATE api_tokens SET expires_at = now() - interval '1 second' WHERE tenant_id = $1 AND token_hash = $2`,
		c.TenantID, opaquetoken.Hash(reg.Token)); err != nil {
		t.Fatal(err)
	}
	if err := tryRegister(k, reg.Token); err == nil {
		t.Error("an expired token registered a runner")
	}

	// Level-one revocation: unused tokens stop working.
	reg, _ = k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "cancelled"})
	if n, err := k.svc.RevokeScope(ctx, c, ScopeRegistrations); err != nil || n < 1 {
		t.Fatalf("RevokeScope(registrations) = %d, %v", n, err)
	}
	if err := tryRegister(k, reg.Token); err == nil {
		t.Error("a cancelled token registered a runner")
	}

	// A registration token is not a login: the session/MCP token lookup
	// must not accept it as the admin who created it.
	reg, _ = k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "not-a-login"})
	tok, err := models.LookupAPIToken(ctx, k.pool, opaquetoken.Hash(reg.Token))
	if err != nil || tok != nil {
		t.Fatalf("LookupAPIToken accepted a registration token: %+v, %v", tok, err)
	}

	// An ordinary API token is not a registration token either.
	plain, hash, _ := opaquetoken.New("kit_")
	if err := models.CreateAPIToken(ctx, k.pool, models.NewAPIToken{
		TenantID: c.TenantID, UserID: &c.UserID, Kind: models.TokenKindMCP, TokenHash: hash, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tryRegister(k, plain); err == nil {
		t.Error("an MCP token registered a runner")
	}
}

func TestOnlyAdminsManageRunners(t *testing.T) {
	k := newKit(t, Options{})
	admin := k.tenant()
	ctx := context.Background()
	for name, c := range map[string]*services.Caller{
		"member":       {TenantID: admin.TenantID, UserID: admin.UserID},
		"nil":          nil,
		"device actor": {TenantID: admin.TenantID, IsAdmin: true, Kind: services.CallerKind("device")},
	} {
		if _, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{}); !errors.Is(err, services.ErrForbidden) {
			t.Errorf("%s: CreateRegistrationToken = %v", name, err)
		}
		if _, err := k.svc.List(ctx, c); !errors.Is(err, services.ErrForbidden) {
			t.Errorf("%s: List = %v", name, err)
		}
		if _, err := k.svc.Revoke(ctx, c, "x"); !errors.Is(err, services.ErrForbidden) {
			t.Errorf("%s: Revoke = %v", name, err)
		}
		if _, err := k.svc.RevokeScope(ctx, c, ScopeAll); !errors.Is(err, services.ErrForbidden) {
			t.Errorf("%s: RevokeScope = %v", name, err)
		}
	}
	for _, bad := range []NewRunner{{Name: "Has Spaces"}, {Name: "../x"}, {MaxSessions: 99}, {MaxSessions: -1}} {
		if _, err := k.svc.CreateRegistrationToken(ctx, admin, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := k.svc.CreateRegistrationToken(ctx, admin, NewRunner{Name: "dup"}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.svc.CreateRegistrationToken(ctx, admin, NewRunner{Name: "dup"}); !errors.Is(err, errNameTaken) {
		t.Errorf("duplicate name = %v", err)
	}
}

// dial opens /runner/stream with a token signed by key, returning the
// HTTP status when the upgrade is refused.
func dial(k *kit, claims jwt.MapClaims, key ed25519.PrivateKey, method jwt.SigningMethod) (int, *websocket.Conn) {
	tok, err := jwt.NewWithClaims(method, claims).SignedString(any(key))
	if method == jwt.SigningMethodNone {
		tok, err = jwt.NewWithClaims(method, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	}
	if err != nil {
		k.t.Fatalf("signing: %v", err)
	}
	ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(k.url, "http")+proto.PathStream,
		http.Header{"Authorization": {"Bearer " + tok}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if resp == nil {
			k.t.Fatalf("dial: %v", err)
		}
		return resp.StatusCode, nil
	}
	return http.StatusSwitchingProtocols, ws
}

func claimsFor(runnerID, tenantID uuid.UUID, exp time.Duration) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"sub": runnerID.String(), "tid": tenantID.String(), "aud": proto.JWTAudience,
		"iat": now.Unix(), "exp": now.Add(exp).Unix(),
	}
}

func TestStreamAuthentication(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	other := k.tenant()
	state, id := k.register(c, NewRunner{})
	ident, _ := runner.LoadIdentity(state)
	key, _ := ident.Key()
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	good := claimsFor(id, c.TenantID, 5*time.Minute)

	status, ws := dial(k, good, key, jwt.SigningMethodEdDSA)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("the runner's own key was refused: %d", status)
	}
	ws.Close()

	noAud := claimsFor(id, c.TenantID, 5*time.Minute)
	delete(noAud, "aud")
	noExp := claimsFor(id, c.TenantID, 5*time.Minute)
	delete(noExp, "exp")
	cases := map[string]struct {
		claims jwt.MapClaims
		key    ed25519.PrivateKey
		method jwt.SigningMethod
	}{
		"signed by another key":  {good, stranger, jwt.SigningMethodEdDSA},
		"unsigned (alg none)":    {good, nil, jwt.SigningMethodNone},
		"expired":                {claimsFor(id, c.TenantID, -2*time.Minute), key, jwt.SigningMethodEdDSA},
		"lives for a day":        {claimsFor(id, c.TenantID, 24*time.Hour), key, jwt.SigningMethodEdDSA},
		"no expiry":              {noExp, key, jwt.SigningMethodEdDSA},
		"wrong audience":         {noAud, key, jwt.SigningMethodEdDSA},
		"another tenant claimed": {claimsFor(id, other.TenantID, 5*time.Minute), key, jwt.SigningMethodEdDSA},
		"unknown runner":         {claimsFor(uuid.New(), c.TenantID, 5*time.Minute), key, jwt.SigningMethodEdDSA},
	}
	for name, tc := range cases {
		if status, ws := dial(k, tc.claims, tc.key, tc.method); status != http.StatusUnauthorized {
			if ws != nil {
				ws.Close()
			}
			t.Errorf("%s: status %d, want 401", name, status)
		}
	}

	// A browser page (it sends Origin) cannot open the stream.
	tok, _ := jwt.NewWithClaims(jwt.SigningMethodEdDSA, good).SignedString(key)
	_, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(k.url, "http")+proto.PathStream,
		http.Header{"Authorization": {"Bearer " + tok}, "Origin": {"https://evil.example"}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a request with an Origin header was upgraded: %v", err)
	}
}

// Level two: a revoked runner's socket is closed at once, it cannot
// reconnect, its sessions are gone, and nothing more is routed to it.
func TestRevokedRunnerIsCutOff(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{Name: "doomed"})
	ctx := context.Background()
	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := k.svc.Revoke(ctx, c, "doomed"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	eventually(t, "the revoked runner's socket to close", func() bool { return k.svc.hub.get(r.id) == nil })

	// The runner tries to reconnect, is told it is revoked, and stops.
	select {
	case <-r.done:
		if !errors.Is(r.err, runner.ErrRevoked) {
			t.Fatalf("runner stopped with %v, want ErrRevoked", r.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the revoked runner kept running")
	}
	// Its key no longer opens the stream, even with a fresh token.
	ident, _ := runner.LoadIdentity(r.state)
	key, _ := ident.Key()
	if status, ws := dial(k, claimsFor(r.id, c.TenantID, 5*time.Minute), key, jwt.SigningMethodEdDSA); status != http.StatusForbidden {
		if ws != nil {
			ws.Close()
		}
		t.Fatalf("revoked runner reconnected: status %d, want 403", status)
	}
	if k.svc.hub.get(r.id) != nil {
		t.Fatal("revoked runner is attached again")
	}
	if _, err := sess.Exec(ctx, "true", time.Second); !errors.Is(err, ErrSessionLost) {
		t.Fatalf("session on a revoked runner = %v, want ErrSessionLost", err)
	}
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("Open after revoking the only runner = %v, want ErrNoRunner", err)
	}
	runners, _ := k.svc.List(ctx, c)
	if len(runners) != 1 || runners[0].State != "revoked" {
		t.Fatalf("listing after revoke: %+v", runners)
	}
	// The name is free again.
	if _, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "doomed"}); err != nil {
		t.Fatalf("reusing a revoked runner's name: %v", err)
	}
}

// A runner revoked by another Kit process (only the database says so) is
// still cut off, within one heartbeat.
func TestRevocationReachesOtherProcesses(t *testing.T) {
	k := newKit(t, Options{PingInterval: 150 * time.Millisecond})
	c := k.tenant()
	r := k.startRunner(c, NewRunner{})
	if _, err := revokeRunner(context.Background(), k.pool, c.TenantID, r.id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.done:
		if !errors.Is(r.err, runner.ErrRevoked) {
			t.Fatalf("runner stopped with %v, want ErrRevoked", r.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a runner revoked in the database stayed connected")
	}
}

func TestRevokeAllCutsEveryRunner(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	a := k.startRunner(c, NewRunner{Name: "a"})
	b := k.startRunner(c, NewRunner{Name: "b"})
	pending, _ := k.svc.CreateRegistrationToken(context.Background(), c, NewRunner{Name: "pending"})
	n, err := k.svc.RevokeScope(context.Background(), c, ScopeAll)
	if err != nil || n != 2 {
		t.Fatalf("RevokeScope(all) = %d, %v; want the 2 registered runners", n, err)
	}
	eventually(t, "both sockets to close", func() bool {
		return k.svc.hub.get(a.id) == nil && k.svc.hub.get(b.id) == nil
	})
	if err := tryRegister(k, pending.Token); err == nil {
		t.Fatal("a pending registration survived revoke all")
	}
}

func TestMinimumVersion(t *testing.T) {
	k := newKit(t, Options{MinVersion: "v1.2.0"})
	c := k.tenant()
	requireBwrap(t)
	state, id := k.register(c, NewRunner{})
	r, err := runner.New(runner.Config{
		StateDir: state, HostRoot: true, Version: "v1.1.9", Limits: runner.LimitsOff, Logger: quietLog(),
		BackoffMin: 20 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = r.Run(ctx)
	if k.isOnline(c, id) {
		t.Fatal("a runner older than the minimum version came online")
	}
	// The same runner at the minimum is welcome.
	state2, id2 := k.register(c, NewRunner{})
	k.run(c, state2, id2, runner.Config{Version: "v1.2.0"})
}
