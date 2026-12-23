package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/testdb"
	"github.com/mrdon/kit/internal/tools/approval"
	"github.com/mrdon/kit/internal/web"
)

// cardCreator hands out card ids the test can approve.
type cardCreator struct {
	last  uuid.UUID
	body  string
	count int
}

func (c *cardCreator) CreateGateCard(_ context.Context, _ *ExecContext, _ string, _ json.RawMessage, p GateCardPreview) (uuid.UUID, string, error) {
	c.last, c.body = uuid.New(), p.Body
	c.count++
	return c.last, "", nil
}

type fetchWorld struct {
	t     *testing.T
	reg   *Registry
	cards *cardCreator
	ec    *ExecContext
}

// fetchTestURL is an address the fetcher itself refuses (a private IP), so
// a call the gate lets through ends in "Failed to fetch" with no network.
const fetchTestURL = "http://127.0.0.1/a?b=1"

func newFetchWorld(t *testing.T) *fetchWorld {
	t.Helper()
	pool, ctx := testdb.Open(t), context.Background()
	team := "T_fetch_" + uuid.NewString()
	tenant, err := models.UpsertTenant(ctx, pool, team, "fetch", "x", models.SanitizeSlug("fetch-"+uuid.NewString(), team), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, "DELETE FROM tenants WHERE id = $1", tenant.ID) })
	w := &fetchWorld{t: t, reg: &Registry{handlers: map[string]HandlerFunc{}}, cards: &cardCreator{}}
	registerWebTools(w.reg)
	prev := currentGateCreator
	SetGateCreator(w.cards)
	t.Cleanup(func() { SetGateCreator(prev) })
	w.ec = &ExecContext{Ctx: ctx, Pool: pool, Tenant: tenant, Fetcher: web.NewFetcher(nil)}
	w.ec.User = w.user()
	w.ec.Session = w.session()
	return w
}

func (w *fetchWorld) user() *models.User {
	w.t.Helper()
	u, err := models.GetOrCreateUser(w.ec.Ctx, w.ec.Pool, w.ec.Tenant.ID, "U_"+uuid.NewString()[:8], "P", "")
	if err != nil {
		w.t.Fatal(err)
	}
	return u
}

func (w *fetchWorld) session() *models.Session {
	w.t.Helper()
	s, err := models.CreateSession(w.ec.Ctx, w.ec.Pool, w.ec.Tenant.ID, "C", uuid.NewString(), w.ec.User.ID, false)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

// opened calls web_fetch and reports whether it got as far as fetching.
func (w *fetchWorld) opened(ec *ExecContext, url string) bool {
	w.t.Helper()
	in, _ := json.Marshal(map[string]string{"url": url})
	res, err := w.reg.ExecuteWithResult(ec, "web_fetch", in)
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.HasPrefix(res.Output, "Failed to fetch")
}

func (w *fetchWorld) as(u *models.User) *ExecContext {
	return &ExecContext{Ctx: w.ec.Ctx, Pool: w.ec.Pool, Tenant: w.ec.Tenant, Fetcher: w.ec.Fetcher, User: u}
}

func (w *fetchWorld) approve(card uuid.UUID) *ExecContext {
	ec := w.as(w.user()) // whoever approves need not be who asked
	ec.Ctx = approval.WithToken(ec.Ctx, approval.Mint(card, uuid.New()))
	return ec
}

func TestFetch_OnlyWhatAPersonTyped(t *testing.T) {
	w := newFetchWorld(t)
	if w.opened(w.ec, fetchTestURL) || w.cards.count != 1 || !strings.Contains(w.cards.body, fetchTestURL) {
		t.Fatalf("an address nobody typed must file a card showing it: count=%d body=%q", w.cards.count, w.cards.body)
	}
	w.ec.AllowTyped("can you read <" + fetchTestURL + "|this>?")
	if !w.opened(w.ec, fetchTestURL) {
		t.Fatal("an address the person typed should open")
	}
	if !w.opened(w.as(w.ec.User), fetchTestURL) {
		t.Error("a later run of theirs, like a scheduled job, should open it too")
	}
	if w.opened(w.as(w.user()), fetchTestURL) {
		t.Error("someone else's run opened it")
	}
	for _, u := range []string{
		"http://127.0.0.1/a?b=2", "http://127.0.0.1/a?b=1&code=123456", "http://127.0.0.1/a", "http://127.0.0.1/a/123456?b=1",
		"http://127.0.0.1:81/a?b=1", "http://123456@127.0.0.1/a?b=1", "http://123456.127.0.0.1/a?b=1",
	} {
		if w.opened(w.ec, u) {
			t.Errorf("a changed address opened: %s", u)
		}
	}
}

func TestFetch_Approval(t *testing.T) {
	w := newFetchWorld(t)
	w.opened(w.ec, fetchTestURL)
	card := w.cards.last
	if w.opened(w.approve(card), "http://127.0.0.1/other") {
		t.Error("a card approved for one address opened another")
	}
	// What resolving a card written with create_decision looks like.
	if w.opened(w.approve(uuid.New()), fetchTestURL) {
		t.Error("an approval of a card that never showed the address opened it")
	}
	if w.opened(w.ec, fetchTestURL) {
		t.Fatal("opened before anyone approved")
	}
	if !w.opened(w.approve(card), fetchTestURL) {
		t.Fatal("an approved address should open")
	}
	if !w.opened(w.ec, fetchTestURL) {
		t.Error("once approved, the person's runs should not ask again")
	}
}

func TestFetch_LinksOnAPage(t *testing.T) {
	w := newFetchWorld(t)
	var links []string
	for i := range maxFollowedLinks + 1 {
		links = append(links, fmt.Sprintf("http://127.0.0.1/p%d", i))
	}
	page := &web.Page{Links: append([]string{"http://127.0.0.2/away"}, links...)}
	w.ec.notePage(fetchTestURL, page)
	if w.opened(w.ec, "http://127.0.0.2/away") {
		t.Error("a link to another site was followed")
	}
	for i, l := range links {
		if got, want := w.opened(w.ec, l), i < maxFollowedLinks; got != want {
			t.Errorf("link %d followed = %v, want %v", i, got, want)
		}
	}

	// The session reads mail: a page link may be the one the mail wants.
	w.ec.trail = fetchTrail{}
	w.ec.notePage(fetchTestURL, page)
	if err := models.AppendSessionEvent(w.ec.Ctx, w.ec.Pool, w.ec.Tenant.ID, w.ec.Session.ID, models.EventTypeAssistantTurn,
		map[string]any{"content": []map[string]any{{"type": "tool_use", "name": "read_email", "id": "x"}}}); err != nil {
		t.Fatal(err)
	}
	if w.opened(w.ec, links[0]) {
		t.Error("a page link was followed after the session read mail")
	}
	w.ec.AllowTyped(links[0])
	if !w.opened(w.ec, links[0]) {
		t.Error("the person typing it is their say, mail or not")
	}
}

func TestTypedHashes(t *testing.T) {
	for text, want := range map[string]string{
		"see https://x.example/a?b=1&c=2.":             "https://x.example/a?b=1&c=2",
		"<https://x.example/a?b=1&amp;c=2|x.example>":  "https://x.example/a?b=1&c=2",
		"look at x.example/menu, please":               "https://x.example/menu",
		"X.Example":                                    "http://x.example/",
		"(https://x.example/wiki/A_(b))":               "https://x.example/wiki/A_(b)",
		"[menu](https://x.example/menu)":               "https://x.example/menu",
		"https://x.example/a#part and something after": "https://x.example/a",
	} {
		hash, ok := fetchHash(want)
		if got := typedHashes(text); !ok || !got[hash] {
			t.Errorf("%q does not allow %s", text, want)
		}
	}
	mail, _ := fetchHash("https://evil.example")
	if typedHashes("write to bob@evil.example")[mail] {
		t.Error("an email address was read as a web address")
	}
}
