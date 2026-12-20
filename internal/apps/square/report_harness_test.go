package square

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
)

// fakeSquare answers Reporting API calls with canned rows per view and
// records every query and the bearer token it came with.
type fakeSquare struct {
	srv  *httptest.Server
	mu   sync.Mutex
	rows map[string][]map[string]any // view prefix ("Sales", ...) -> rows
	qs   []reportingQuery
	auth []string
	// injected is the filter list Square echoes back.
	injected []reportingFilter
	// full, when it returns true for a query, makes the answer a full page.
	full func(q reportingQuery) bool
}

// rowsInRange keeps the rows whose date column (a key ending local_date,
// or "_date" for views without one) is inside the query's date range.
func rowsInRange(rows []map[string]any, q reportingQuery) []map[string]any {
	if len(q.TimeDimensions) == 0 || len(q.TimeDimensions[0].DateRange) < 2 {
		return rows
	}
	lo, hi := q.TimeDimensions[0].DateRange[0][:10], q.TimeDimensions[0].DateRange[1][:10]
	var out []map[string]any
	for _, r := range rows {
		day := ""
		for k, v := range r {
			if strings.HasSuffix(k, "local_date") || k == "_date" {
				day, _ = v.(string)
			}
		}
		if day == "" || (day >= lo && day <= hi) {
			out = append(out, r)
		}
	}
	return out
}

func newFakeSquare(t *testing.T, rows map[string][]map[string]any) *fakeSquare {
	t.Helper()
	f := &fakeSquare{rows: rows}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req reportingRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.qs = append(f.qs, req.Query)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		view := ""
		if len(req.Query.TimeDimensions) > 0 {
			view, _, _ = strings.Cut(req.Query.TimeDimensions[0].Dimension, ".")
		}
		w.Header().Set("Content-Type", "application/json")
		data := rowsInRange(f.rows[view], req.Query)
		if f.full != nil && f.full(req.Query) {
			data = make([]map[string]any, reportingPageLimit)
			for i := range data {
				data[i] = map[string]any{}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  data,
			"query": map[string]any{"filters": f.injected},
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSquare) lastQuery(t *testing.T) reportingQuery {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.qs) == 0 {
		t.Fatal("Square was never called")
	}
	return f.qs[len(f.qs)-1]
}

func (f *fakeSquare) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.qs)
}

// reportWorld is one workspace with Square connected to a fake, an admin, a
// plain member and a named agent.
type reportWorld struct {
	t      *testing.T
	pool   *pgxpool.Pool
	app    *App
	enc    *crypto.Encryptor
	fake   *fakeSquare
	tenant *models.Tenant
	admin  *models.User
	member *models.User
	agent  *models.User
}

func newReportWorld(t *testing.T, rows map[string][]map[string]any) *reportWorld {
	t.Helper()
	old := services.AgentRequesterCheck
	services.AgentRequesterCheck = func(context.Context, *services.Caller) error { return nil }
	t.Cleanup(func() { services.AgentRequesterCheck = old })
	pool := testdb.Open(t)
	enc, err := crypto.NewEncryptor(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	w := &reportWorld{t: t, pool: pool, enc: enc, fake: newFakeSquare(t, rows)}
	w.app = &App{pool: pool, enc: enc, apiBase: w.fake.srv.URL}
	w.tenant = w.newTenant("America/Denver")
	w.connect(w.tenant, "token-"+w.tenant.Slug)
	w.admin = w.newUser(w.tenant, "admin", false, models.RoleAdmin)
	w.member = w.newUser(w.tenant, "member", false)
	w.agent = w.newUser(w.tenant, "agent", true)
	return w
}

func (w *reportWorld) newTenant(tz string) *models.Tenant {
	w.t.Helper()
	ctx := context.Background()
	teamID := "T_sq_" + uuid.NewString()
	slug := models.SanitizeSlug("sq-"+uuid.NewString(), teamID)
	tn, err := models.UpsertTenant(ctx, w.pool, teamID, "sq-test", "encrypted-placeholder", slug, nil, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _, _ = w.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tn.ID) })
	if _, err := w.pool.Exec(ctx, "UPDATE tenants SET timezone = $2 WHERE id = $1", tn.ID, tz); err != nil {
		w.t.Fatal(err)
	}
	tn.Timezone = tz
	return tn
}

func (w *reportWorld) newUser(tn *models.Tenant, name string, agent bool, roles ...string) *models.User {
	w.t.Helper()
	ctx := context.Background()
	u, err := models.GetOrCreateUser(ctx, w.pool, tn.ID, "U_"+uuid.NewString()[:8], name, "")
	if err != nil {
		w.t.Fatal(err)
	}
	if agent {
		if _, err := w.pool.Exec(ctx, "UPDATE users SET is_agent = true WHERE id = $1 AND tenant_id = $2", u.ID, tn.ID); err != nil {
			w.t.Fatal(err)
		}
		u.IsAgent = true
	}
	for _, r := range roles {
		if _, err := models.GetOrCreateRole(ctx, w.pool, tn.ID, r, ""); err != nil {
			w.t.Fatal(err)
		}
		if err := models.AssignRole(ctx, w.pool, tn.ID, u.ID, r); err != nil {
			w.t.Fatal(err)
		}
	}
	return u
}

// connect stores an encrypted Square token for the tenant.
func (w *reportWorld) connect(tn *models.Tenant, token string) {
	w.t.Helper()
	ctx := context.Background()
	creator := w.newUser(tn, "setup", false)
	p, err := models.CreatePendingIntegration(ctx, w.pool, tn.ID, creator.ID, Provider, AuthType, nil, 5*time.Minute)
	if err != nil {
		w.t.Fatal(err)
	}
	enc, err := w.enc.Encrypt(token)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := models.CompletePendingIntegration(ctx, w.pool, tn.ID, p.ID, nil, &enc, nil, nil); err != nil {
		w.t.Fatal(err)
	}
}

func (w *reportWorld) caller(tn *models.Tenant, u *models.User) *services.Caller {
	w.t.Helper()
	cr, err := services.NewRoleService(w.pool).ResolveCallerRoles(context.Background(), tn, u.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	return services.NewUserCaller(tn, u, cr)
}
