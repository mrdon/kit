package invoices

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
)

// coreCall is one request the fake core received.
type coreCall struct {
	Op     string
	Header http.Header
	Body   map[string]any
}

// fakeCore is an httptest stand-in for the invoicing core's
// POST /v1/ops/{name}. Each op answers with a canned status and body.
type fakeCore struct {
	srv     *httptest.Server
	mu      sync.Mutex
	calls   []coreCall
	answers map[string][]cannedAnswer // per op, consumed in order; the last repeats
	// oauth, when set, serves the core's /oauth/ endpoints (oauth_test.go).
	oauth http.Handler
}

type cannedAnswer struct {
	Status int
	Body   string
}

func newFakeCore(t *testing.T) *fakeCore {
	t.Helper()
	f := &fakeCore{answers: map[string][]cannedAnswer{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCore) on(op string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[op] = append(f.answers[op], cannedAnswer{status, body})
}

func (f *fakeCore) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	oauth := f.oauth
	f.mu.Unlock()
	if oauth != nil && strings.HasPrefix(r.URL.Path, "/oauth/") {
		oauth.ServeHTTP(w, r)
		return
	}
	op := strings.TrimPrefix(r.URL.Path, "/v1/ops/")
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.calls = append(f.calls, coreCall{Op: op, Header: r.Header.Clone(), Body: body})
	ans := cannedAnswer{http.StatusNotFound, `{"error":{"code":"not_found","message":"no such op in fake"}}`}
	if list := f.answers[op]; len(list) > 0 {
		ans = list[0]
		if len(list) > 1 {
			f.answers[op] = list[1:]
		}
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ans.Status)
	_, _ = io.WriteString(w, ans.Body)
}

func (f *fakeCore) callsTo(op string) []coreCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []coreCall
	for _, c := range f.calls {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

func ok(data string) string {
	return `{"data":` + data + `,"meta":{"request_id":"req_1","replayed":false}}`
}

// fakeCards records cards instead of writing them.
type fakeCards struct {
	mu      sync.Mutex
	created []CardInput
	ids     []uuid.UUID
	closed  map[uuid.UUID]string
	// failCreates / failCloses make the next n calls fail, to test retries.
	failCreates int
	failCloses  int
}

var errFakeCards = errors.New("fake cards: injected failure")

func (c *fakeCards) add(in CardInput) (uuid.UUID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failCreates > 0 {
		c.failCreates--
		return uuid.Nil, errFakeCards
	}
	id := uuid.New()
	c.created = append(c.created, in)
	c.ids = append(c.ids, id)
	return id, nil
}

func (c *fakeCards) CreateApprovalCard(_ context.Context, _ uuid.UUID, in CardInput) (uuid.UUID, error) {
	return c.add(in)
}

func (c *fakeCards) CreateBriefing(_ context.Context, _ uuid.UUID, in CardInput) (uuid.UUID, error) {
	return c.add(in)
}

func (c *fakeCards) CloseCard(_ context.Context, _, cardID uuid.UUID, note string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failCloses > 0 {
		c.failCloses--
		return errFakeCards
	}
	if c.closed == nil {
		c.closed = map[uuid.UUID]string{}
	}
	c.closed[cardID] = note
	return nil
}

// fakeNotifier records Slack messages.
type fakeNotifier struct {
	mu    sync.Mutex
	dms   []string // "<slack id>: <text>"
	posts []string // "<channel>/<thread>: <text>"
}

func (n *fakeNotifier) DM(_ context.Context, _ uuid.UUID, slackUserID, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dms = append(n.dms, slackUserID+": "+text)
	return nil
}

func (n *fakeNotifier) Post(_ context.Context, _ uuid.UUID, channel, threadTS, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.posts = append(n.posts, channel+"/"+threadTS+": "+text)
	return nil
}

// testEnv is a Kit app wired to a fake core and fake card/Slack surfaces.
type testEnv struct {
	app      *App
	core     *fakeCore
	cards    *fakeCards
	notifier *fakeNotifier
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	enc, err := crypto.NewEncryptor(hex.EncodeToString(key))
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	e := &testEnv{core: newFakeCore(t), cards: &fakeCards{}, notifier: &fakeNotifier{}}
	e.app = &App{pool: testdb.Open(t), enc: enc, baseURL: "https://kit.example", cards: e.cards,
		notifier: e.notifier, now: time.Now}
	e.app.httpClient = e.core.srv.Client()
	return e
}

// newTenant makes a throwaway tenant (removed on cleanup) and returns it.
func newTenant(t *testing.T, e *testEnv) *models.Tenant {
	t.Helper()
	ctx := context.Background()
	teamID := "T_inv_" + uuid.NewString()
	slug := models.SanitizeSlug("inv-"+uuid.NewString()[:8], teamID)
	tenant, err := models.UpsertTenant(ctx, e.app.pool, teamID, "Example Brewing", "encrypted-placeholder", slug, nil, nil)
	if err != nil {
		t.Fatalf("creating tenant: %v", err)
	}
	t.Cleanup(func() { _, _ = e.app.pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	return tenant
}

func newUser(t *testing.T, e *testEnv, tenantID uuid.UUID, slackID, name string) *models.User {
	t.Helper()
	u, err := models.GetOrCreateUser(context.Background(), e.app.pool, tenantID, slackID, name, "")
	if err != nil {
		t.Fatalf("creating user: %v", err)
	}
	return u
}

// connect stores the tenant's invoicing-core integration the way the setup
// form does: secrets encrypted into the token columns.
func connect(t *testing.T, e *testEnv, tenantID, adminID uuid.UUID, baseURL, apiKey, secret, owner string) {
	t.Helper()
	ctx := context.Background()
	p, err := models.CreatePendingIntegration(ctx, e.app.pool, tenantID, adminID, Provider, AuthType, nil, 5*time.Minute)
	if err != nil {
		t.Fatalf("pending integration: %v", err)
	}
	keyEnc, _ := e.app.enc.Encrypt(apiKey)
	var secEnc *string
	if secret != "" {
		s, _ := e.app.enc.Encrypt(secret)
		secEnc = &s
	}
	cfg := map[string]any{"base_url": baseURL, "owner_slack_user_id": owner}
	if _, err := models.CompletePendingIntegration(ctx, e.app.pool, tenantID, p.ID, nil, &keyEnc, secEnc, cfg); err != nil {
		t.Fatalf("complete integration: %v", err)
	}
}

// sign builds an Invoices-Signature header the way the core does.
func sign(body []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(m.Sum(nil))
}
