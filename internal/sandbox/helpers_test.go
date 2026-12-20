package sandbox

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/sandbox/runner"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/testdb"
)

// tryRedis returns a Redis-backed Presence, or nil when no Redis
// answers ($REDIS_URL, else the docker compose one on 6389).
func tryRedis(t *testing.T) Presence {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://localhost:6389"
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Logf("REDIS_URL does not parse: %v", err)
		return nil
	}
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Logf("no Redis at %s: %v", url, err)
		return nil
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return NewRedisPresence(rdb)
}

// testRedis is for tests that are about Redis: it skips without one.
func testRedis(t *testing.T) Presence {
	t.Helper()
	p := tryRedis(t)
	if p == nil {
		t.Skip("skipping: this test needs Redis and none answers (make up)")
	}
	return p
}

// testPresence is what most tests use: Redis as in production when there
// is one, else the in-memory presence dev uses, so a machine without
// Redis (CI) still runs them.
func testPresence(t *testing.T) Presence {
	t.Helper()
	if p := tryRedis(t); p != nil {
		return p
	}
	t.Log("NOTE: no Redis; running with in-memory presence")
	return NewMemoryPresence()
}

// requireBwrap skips when this machine cannot start a bubblewrap sandbox.
func requireBwrap(t *testing.T) {
	t.Helper()
	_, err := runner.Check("")
	if errors.Is(err, runner.ErrNotIsolated) {
		t.Fatalf("the sandbox leaks: %v", err) // never a reason to skip
	}
	if err != nil {
		t.Skipf("skipping: no working bubblewrap sandbox here: %v", strings.SplitN(err.Error(), "\n", 2)[0])
	}
}

// kit is a Kit-side Service behind a real HTTP server, with the same
// short read and write timeouts cmd/kit sets, so a test would notice if
// the WebSocket did not outlive them.
type kit struct {
	t    *testing.T
	pool *pgxpool.Pool
	svc  *Service
	url  string
	// presence and handler let a test "redeploy" Kit: a new Service on
	// the same database, presence and URL (redeploy).
	presence Presence
	handler  *atomic.Pointer[http.Handler]
}

// redeploy replaces the Kit process: the old Service stops the way a
// killed process does (crash) or shuts down cleanly, and a new one
// serves the same URL against the same database and presence.
func (k *kit) redeploy(opts Options, crash bool) *Service {
	k.t.Helper()
	old := k.svc
	if crash {
		old.Halt()
	} else {
		old.Close()
	}
	if opts.PingInterval == 0 {
		opts.PingInterval = 300 * time.Millisecond
	}
	opts.BaseURL = k.url
	k.svc = New(k.pool, k.presence, opts)
	k.serve(k.svc)
	k.t.Cleanup(k.svc.Close)
	return old
}

func (k *kit) serve(svc *Service) {
	mux := http.NewServeMux()
	svc.Routes(mux)
	var h http.Handler = mux
	k.handler.Store(&h)
}

// down makes Kit unreachable: every request is refused.
func (k *kit) down() {
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	k.handler.Store(&h)
	k.svc.Halt()
}

func newKit(t *testing.T, opts Options) *kit {
	t.Helper()
	return newKitWithPresence(t, testPresence(t), opts)
}

func newKitWithPresence(t *testing.T, p Presence, opts Options) *kit {
	t.Helper()
	pool := testdb.Open(t)
	if opts.PingInterval == 0 {
		opts.PingInterval = 300 * time.Millisecond
	}
	svc := New(pool, p, opts)
	k := &kit{t: t, pool: pool, svc: svc, presence: p, handler: &atomic.Pointer[http.Handler]{}}
	k.serve(svc)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*k.handler.Load()).ServeHTTP(w, r)
	}))
	srv.Config.ReadTimeout = time.Second
	srv.Config.WriteTimeout = time.Second
	srv.Start()
	t.Cleanup(func() {
		svc.Close()
		srv.Close()
	})
	svc.opts.BaseURL = srv.URL
	k.url = srv.URL
	return k
}

// tenant creates a throwaway workspace and returns an admin caller in it.
func (k *kit) tenant() *services.Caller {
	k.t.Helper()
	ctx := context.Background()
	teamID := "T_sbx_" + uuid.NewString()
	slug := models.SanitizeSlug("sbx-"+uuid.NewString(), teamID)
	tenant, err := models.UpsertTenant(ctx, k.pool, teamID, "sandbox-test", "encrypted-placeholder", slug, nil, nil)
	if err != nil {
		k.t.Fatalf("creating tenant: %v", err)
	}
	k.t.Cleanup(func() {
		_, _ = k.pool.Exec(context.Background(), "DELETE FROM tenants WHERE id = $1", tenant.ID)
	})
	user, err := models.GetOrCreateUser(ctx, k.pool, tenant.ID, "U_"+uuid.NewString()[:8], "Sandbox Admin", "")
	if err != nil {
		k.t.Fatalf("creating user: %v", err)
	}
	return &services.Caller{TenantID: tenant.ID, UserID: user.ID, IsAdmin: true}
}

// liveTestRunner is an in-process kit-runner connected to a kit.
type liveTestRunner struct {
	*runner.Runner
	id    uuid.UUID
	state string
	done  chan struct{} // closed when Run returns
	err   error         // what Run returned
	stop  context.CancelFunc
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// register redeems a fresh token and returns the runner's state dir.
func (k *kit) register(c *services.Caller, in NewRunner) (state string, id uuid.UUID) {
	k.t.Helper()
	reg, err := k.svc.CreateRegistrationToken(context.Background(), c, in)
	if err != nil {
		k.t.Fatalf("creating registration token: %v", err)
	}
	state = k.t.TempDir()
	ident, err := runner.Register(context.Background(), runner.RegisterOptions{
		StateDir: state, URL: k.url, Token: reg.Token, Version: "v0.0.0-test",
	})
	if err != nil {
		k.t.Fatalf("registering runner: %v", err)
	}
	return state, uuid.MustParse(ident.RunnerID)
}

// startRunner registers a real runner (host-root, real bubblewrap), runs
// it in-process and waits until Kit has it online.
func (k *kit) startRunner(c *services.Caller, in NewRunner) *liveTestRunner {
	k.t.Helper()
	requireBwrap(k.t)
	state, id := k.register(c, in)
	return k.run(c, state, id, runner.Config{})
}

func (k *kit) run(c *services.Caller, state string, id uuid.UUID, cfg runner.Config) *liveTestRunner {
	k.t.Helper()
	cfg.StateDir, cfg.HostRoot, cfg.Logger = state, true, quietLog()
	if cfg.Version == "" {
		cfg.Version = "v0.0.0-test"
	}
	if cfg.Limits == "" {
		cfg.Limits = runner.LimitsOff
	}
	cfg.BackoffMin, cfg.BackoffMax = 50*time.Millisecond, 200*time.Millisecond
	r, err := runner.New(cfg)
	if err != nil {
		k.t.Fatalf("starting runner: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lt := &liveTestRunner{Runner: r, id: id, state: state, done: make(chan struct{}), stop: cancel}
	go func() {
		lt.err = r.Run(ctx)
		close(lt.done)
	}()
	k.t.Cleanup(func() {
		cancel()
		select {
		case <-lt.done:
		case <-time.After(10 * time.Second):
		}
	})
	k.waitOnline(c, id)
	return lt
}

func (k *kit) isOnline(c *services.Caller, id uuid.UUID) bool {
	_, ok := k.svc.hub.info(c.TenantID)[id]
	return ok
}

func (k *kit) waitOnline(c *services.Caller, id uuid.UUID) {
	k.t.Helper()
	eventually(k.t, "runner to come online", func() bool { return k.isOnline(c, id) })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func mustUUID(s string) uuid.UUID { return uuid.MustParse(s) }
