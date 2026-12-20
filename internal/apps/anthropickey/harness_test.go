package anthropickey

// A real database, the real integrations, cards and tools packages, and an
// httptest stand-in for api.anthropic.com. No test here makes a live call
// or holds a real key.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/console"
	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
)

const (
	globalKey = "sk-ant-fake-global-0000"
	// Shaped like the owner's real key (sk-ant-usr…), which the doc's
	// original sk-ant-api rule would have refused.
	goodKey    = "sk-ant-usr-fake-workspace-7777"
	secondKey  = "sk-ant-api03-fake-workspace-8888"
	oauthToken = "sk-ant-oat01-fake-subscription-4444"
	deadKey    = "sk-ant-api03-fake-revoked-9999"
)

var initApps sync.Once

// fakeAPI records the key on every request; deadKey gets a 401.
type fakeAPI struct {
	mu   sync.Mutex
	seen []string // "<path> <key>"
	srv  *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		f.mu.Lock()
		f.seen = append(f.seen, r.URL.Path+" "+key)
		f.mu.Unlock()
		if key == deadKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) saw(entry string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.seen {
		if s == entry {
			n++
		}
	}
	return n
}

type world struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	enc    *crypto.Encryptor
	api    *fakeAPI
	llm    *anthropic.Client
	mux    *http.ServeMux
	tenant *models.Tenant
	admin  *services.Caller
	member *services.Caller
	logs   *bytes.Buffer
	signer *auth.SessionSigner
}

// newWorld builds a tenant with an admin and a plain member and wires the
// package singletons the way cmd/kit/main.go does. Tests share that
// process-wide state and must not run in parallel.
func newWorld(t *testing.T) *world {
	t.Helper()
	pool := testdb.Open(t)
	initApps.Do(func() { apps.Init(pool) })
	enc, err := crypto.NewEncryptor(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	w := &world{t: t, ctx: context.Background(), pool: pool, enc: enc, api: newFakeAPI(t), logs: &bytes.Buffer{}}
	w.llm = anthropic.NewClientAt(globalKey, w.api.srv.URL)

	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLog) })

	llmkeys.Configure(pool, enc)
	llmkeys.SetAdminNotifier(instance.notifyAdmins)
	integrations.Configure(enc, "http://kit.test", "test-signing-secret")
	Configure(w.llm, "http://kit.test")
	w.signer, err = auth.NewSessionSigner("anthropickey-test-secret-with-plenty-of-entropy")
	if err != nil {
		t.Fatalf("session signer: %v", err)
	}
	console.Configure(w.signer, enc)
	t.Cleanup(func() {
		llmkeys.Wait()
		Configure(nil, "")
		llmkeys.Configure(nil, nil)
		anthropic.SetKeyRejectedHook(nil)
		anthropic.SetKeyAcceptedHook(nil)
	})

	teamID := "T_akey_" + uuid.NewString()
	w.tenant, err = models.UpsertTenant(w.ctx, pool, teamID, "akey-test", "encrypted-placeholder",
		models.SanitizeSlug("akey-"+uuid.NewString(), teamID), nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", w.tenant.ID); err != nil {
			t.Errorf("deleting tenant: %v", err)
		}
	})
	for _, r := range []string{models.RoleAdmin, models.RoleMember} {
		if _, err := models.GetOrCreateRole(w.ctx, pool, w.tenant.ID, r, r); err != nil {
			t.Fatalf("creating role: %v", err)
		}
	}
	w.admin = w.person("Ada Admin", models.RoleAdmin)
	w.member = w.person("Mel Member")

	cardSvc := cards.ServiceForGating()
	policies := tools.NewRegistry(w.ctx, &services.Caller{TenantID: w.tenant.ID, IsAdmin: true}, false).Policies()
	cards.ConfigurePolicyLookup(func(name string) tools.Policy { return policies[name] })
	cards.ConfigureToolExecutor(w.resolveExecutor)
	tools.SetGateCreator(cardSvc)
	t.Cleanup(func() { tools.SetGateCreator(nil) })

	w.mux = http.NewServeMux()
	apps.RegisterAllRoutes(w.mux, pool)
	return w
}

func (w *world) person(name string, roles ...string) *services.Caller {
	w.t.Helper()
	u, err := models.GetOrCreateUser(w.ctx, w.pool, w.tenant.ID, "U"+strings.ToUpper(uuid.NewString()[:10]), name, "UTC")
	if err != nil {
		w.t.Fatalf("creating user: %v", err)
	}
	for _, r := range roles {
		if err := models.AssignRole(w.ctx, w.pool, w.tenant.ID, u.ID, r); err != nil {
			w.t.Fatalf("assigning role: %v", err)
		}
	}
	cr, err := services.NewRoleService(w.pool).ResolveCallerRoles(w.ctx, w.tenant, u.ID)
	if err != nil {
		w.t.Fatalf("resolving roles: %v", err)
	}
	return services.NewUserCaller(w.tenant, u, cr)
}

// resolveExecutor mirrors buildResolveToolExecutor in cmd/kit: an approved
// gated call runs as the approver through the normal registry path.
func (w *world) resolveExecutor(
	ctx context.Context, c *services.Caller, cardID, resolveToken uuid.UUID,
	toolName string, toolArguments json.RawMessage,
) (string, bool, error) {
	user, err := models.GetUserByID(ctx, w.pool, c.TenantID, c.UserID)
	if err != nil || user == nil {
		return "", false, err
	}
	approved := approval.WithToken(ctx, approval.Mint(cardID, resolveToken))
	reg := tools.NewRegistry(approved, c, false)
	ec := &tools.ExecContext{Ctx: approved, Pool: w.pool, Tenant: w.tenant, User: user}
	res, err := reg.ExecuteWithResult(ec, toolName, toolArguments)
	return res.Output, res.Halted, err
}

// agentTool calls a tool the way the agent loop does, as caller.
func (w *world) agentTool(c *services.Caller, name string) (tools.ExecResult, error) {
	w.t.Helper()
	user, err := models.GetUserByID(w.ctx, w.pool, c.TenantID, c.UserID)
	if err != nil || user == nil {
		w.t.Fatalf("loading user: %v", err)
	}
	reg := tools.NewRegistry(w.ctx, c, false)
	ec := &tools.ExecContext{Ctx: w.ctx, Pool: w.pool, Tenant: w.tenant, User: user}
	return reg.ExecuteWithResult(ec, name, json.RawMessage(`{}`))
}

// mcpTool calls one of the app's MCP tools as caller.
func (w *world) mcpTool(c *services.Caller, name string) (text string, isErr bool) {
	w.t.Helper()
	for _, tool := range instance.RegisterMCPTools(w.pool, nil) {
		if tool.Tool.Name != name {
			continue
		}
		var req mcp.CallToolRequest
		req.Params.Name = name
		res, err := tool.Handler(auth.WithCaller(w.ctx, c), req)
		if err != nil {
			w.t.Fatalf("mcp %s: %v", name, err)
		}
		var b strings.Builder
		for _, part := range res.Content {
			if tc, ok := part.(mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return b.String(), res.IsError
	}
	w.t.Fatalf("no MCP tool named %s", name)
	return "", true
}

// setupURL asks set_anthropic_key for a link and returns its path+query.
func (w *world) setupURL() string {
	w.t.Helper()
	res, err := w.agentTool(w.admin, toolSetKey)
	if err != nil {
		w.t.Fatalf("%s: %v", toolSetKey, err)
	}
	i := strings.Index(res.Output, "http://kit.test")
	if i < 0 {
		w.t.Fatalf("no setup link in: %s", res.Output)
	}
	return strings.TrimPrefix(strings.TrimSpace(res.Output[i:]), "http://kit.test")
}

// submit posts a key to the setup form and returns the page it renders.
func (w *world) submit(setupURL, key string) string {
	w.t.Helper()
	u, err := url.Parse(setupURL)
	if err != nil {
		w.t.Fatalf("parsing setup url: %v", err)
	}
	form := url.Values{"token": {u.Query().Get("token")}, "api_key": {key}}
	req := httptest.NewRequest(http.MethodPost, u.Path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, req)
	return rec.Body.String()
}

// setKey runs the whole flow for a key and fails unless it was saved.
func (w *world) setKey(key string) {
	w.t.Helper()
	if page := w.submit(w.setupURL(), key); !strings.Contains(page, "connected and ready") {
		w.t.Fatalf("saving the key failed; page:\n%s", page)
	}
}

// keyUsed makes one model call for the tenant and reports the key it used.
func (w *world) keyUsed() anthropic.KeyInfo {
	w.t.Helper()
	ctx := llmkeys.Stamp(w.ctx, w.pool, w.enc, w.tenant.ID)
	if _, err := w.llm.CreateMessage(ctx, &anthropic.Request{Model: "m", MaxTokens: 1}); err != nil {
		w.t.Fatalf("model call: %v", err)
	}
	return w.llm.KeyInfo(ctx)
}

// keyRow is the stored integrations row for the tenant's key.
type keyRow struct {
	id         uuid.UUID
	ciphertext string
	config     map[string]any
}

func (w *world) storedRow() (row keyRow, found bool) {
	w.t.Helper()
	var (
		id           uuid.UUID
		primaryToken string
		config       map[string]any
		raw          []byte
	)
	err := w.pool.QueryRow(w.ctx, `
		SELECT id, COALESCE(primary_token, ''), config FROM integrations
		WHERE tenant_id = $1 AND provider = $2 AND auth_type = $3 AND user_id IS NULL`,
		w.tenant.ID, llmkeys.Provider, llmkeys.AuthType).Scan(&id, &primaryToken, &raw)
	if err != nil {
		return keyRow{}, false
	}
	_ = json.Unmarshal(raw, &config)
	return keyRow{id: id, ciphertext: primaryToken, config: config}, true
}

func (w *world) pendingCards() []uuid.UUID {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx,
		`SELECT id FROM app_cards WHERE tenant_id = $1 AND state = 'pending' AND kind = 'decision' ORDER BY created_at`, w.tenant.ID)
	if err != nil {
		w.t.Fatalf("listing cards: %v", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			w.t.Fatalf("scanning card: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// consoleDelete presses the console's Disconnect button for an
// integration row, signed in as caller, through the real route.
func (w *world) consoleDelete(c *services.Caller, rowID uuid.UUID) *httptest.ResponseRecorder {
	w.t.Helper()
	issued := httptest.NewRecorder()
	if err := w.signer.Issue(w.ctx, issued, w.pool, w.tenant.ID, c.UserID, "/"+w.tenant.Slug+"/"); err != nil {
		w.t.Fatalf("issuing a session: %v", err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/"+w.tenant.Slug+"/api/integrations/"+rowID.String(), nil)
	req.Header.Set(console.CSRFHeader, "1")
	for _, ck := range issued.Result().Cookies() {
		if ck.Name == auth.SessionCookieName && ck.Value != "" {
			req.AddCookie(ck)
		}
	}
	rec := httptest.NewRecorder()
	w.mux.ServeHTTP(rec, req)
	return rec
}

// cardRoles returns the roles a card is scoped to, and whether it has a
// tenant-wide scope.
func (w *world) cardRoles(cardID uuid.UUID) (roles []string, tenantWide bool) {
	w.t.Helper()
	rows, err := w.pool.Query(w.ctx, `
		SELECT (s.role_id IS NULL AND s.user_id IS NULL), COALESCE(r.name, '')
		FROM app_card_scopes cs
		JOIN scopes s ON s.id = cs.scope_id AND s.tenant_id = cs.tenant_id
		LEFT JOIN roles r ON r.id = s.role_id AND r.tenant_id = s.tenant_id
		WHERE cs.tenant_id = $1 AND cs.card_id = $2`, w.tenant.ID, cardID)
	if err != nil {
		w.t.Fatalf("reading card scopes: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var wide bool
		var role string
		if err := rows.Scan(&wide, &role); err != nil {
			w.t.Fatalf("scanning card scope: %v", err)
		}
		tenantWide = tenantWide || wide
		if role != "" {
			roles = append(roles, role)
		}
	}
	return roles, tenantWide
}

// noKeyInLogs fails if any of the keys reached the log.
func (w *world) noKeyInLogs(keys ...string) {
	w.t.Helper()
	llmkeys.Wait()
	for _, k := range keys {
		if strings.Contains(w.logs.String(), k) {
			w.t.Errorf("a key was logged (%s…)", k[:14])
		}
	}
}
