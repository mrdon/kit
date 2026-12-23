package internal

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/chat"
	"github.com/mrdon/kit/internal/models"
)

// An address counts as a person's only when it arrives in their own
// message. A job's text does not count: a model may have written the job.
func TestTypedAddressesAreRecordedOnlyFromAPersonsMessage(t *testing.T) {
	w := newSlackWorld(t, false)
	ctx := context.Background()
	allowed := func(tenant *models.Tenant) (n int) {
		t.Helper()
		if err := w.app.Pool.QueryRow(ctx, `SELECT count(*) FROM fetch_urls WHERE tenant_id = $1 AND allowed_at IS NOT NULL`, tenant.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	tenant, team := w.workspace("typed")
	w.dm(team, "read <https://x.example/a?b=1&amp;c=2>")
	if n := allowed(tenant); n != 1 {
		t.Errorf("a Slack message with one link recorded %d addresses", n)
	}

	user, err := models.GetOrCreateUser(ctx, w.app.Pool, tenant.ID, "U_WEB", "Web", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if err := chat.Execute(ctx, chat.ExecuteInput{
		Pool: w.app.Pool, Agent: w.app.Agent, Tenant: tenant, User: user,
		Text: "read https://x.example/web", ClientSessionID: uuid.NewString(),
	}, func(chat.EventType, any) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := allowed(tenant); n != 2 {
		t.Errorf("after a web chat message: %d addresses, want 2", n)
	}

	session, err := models.CreateSession(ctx, w.app.Pool, tenant.ID, "C", uuid.NewString(), user.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	const text = "read https://evil.example/from-an-email"
	if err := w.app.Agent.Run(ctx, agent.RunInput{
		Tenant: tenant, User: user, Session: session, Channel: "web:job", UserText: text, TypedText: text,
		Job: &agent.JobContext{ID: uuid.New(), Description: text},
	}); err != nil {
		t.Fatal(err)
	}
	if n := allowed(tenant); n != 2 {
		t.Errorf("a job's text recorded an address: %d, want 2", n)
	}
}
