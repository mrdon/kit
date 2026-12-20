package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/sandbox/proto"
)

// Limits fail closed: a runner that cannot cap a session's memory, CPU
// and process count is connected and listed, and never given a session.
// Only a host-root development runner is let off.
func TestUnlimitedRunnerGetsNoSessions(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	f := k.connectFake(c, NewRunner{Name: "unbounded"}, proto.HelloParams{RootMode: "image", Limits: "none"})
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("a session was routed to a runner with no limits: %v", err)
	}
	rows, _ := k.svc.List(ctx, c)
	if text := FormatRunners(rows); !strings.Contains(text, "unbounded: online") || !strings.Contains(text, "NOT USED") {
		t.Fatalf("the listing does not say why the runner is idle:\n%s", text)
	}
	// A runner that makes up a limits value is treated as having none.
	other := k.tenant()
	k.connectFake(other, NewRunner{}, proto.HelloParams{RootMode: "image", Limits: "trust-me"})
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: other.TenantID}); !errors.Is(err, agents.ErrNoRunner) {
		t.Fatalf("an unknown limits value was trusted: %v", err)
	}
	_ = f

	dev := k.tenant()
	k.connectFake(dev, NewRunner{}, proto.HelloParams{RootMode: "host", Limits: "none"})
	openOn(t, k, dev.TenantID)
	bounded := k.tenant()
	k.connectFake(bounded, NewRunner{}, proto.HelloParams{RootMode: "image", Limits: "systemd"})
	openOn(t, k, bounded.TenantID)
}

// A session nobody closes (its caller died, or only the runner's TTL
// ended it) must not hold its slot for ever: Kit's own timer at
// expires_at marks it lost and frees the slot.
func TestKitExpiresSessionAndFreesSlot(t *testing.T) {
	k := newKit(t, Options{})
	c := k.tenant()
	ctx := context.Background()
	// This runner never expires anything itself.
	f := k.connectFake(c, NewRunner{MaxSessions: 1}, proto.HelloParams{})
	sess, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID, TTL: 400 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.svc.Sandbox().Open(ctx, agents.SandboxOpenRequest{TenantID: c.TenantID}); !errors.Is(err, agents.ErrRunnersBusy) {
		t.Fatalf("the runner's one slot was not held: %v", err)
	}
	eventually(t, "the slot to be freed at expires_at", func() bool {
		return k.svc.hub.info(c.TenantID)[f.id].sessions == 0
	})
	row, err := getSession(ctx, k.pool, c.TenantID, uuid.MustParse(sess.ID()))
	if err != nil || row == nil || row.Status != statusExpired {
		t.Fatalf("session row after expiry: %+v, %v", row, err)
	}
	if _, err := sess.Exec(ctx, "true", time.Second); !errors.Is(err, ErrSessionLost) {
		t.Fatalf("Exec on an expired session: %v", err)
	}
	eventually(t, "Kit to tell the runner to drop the session", func() bool { return f.closes.Load() >= 1 })
	// The slot is usable again, and closing the dead session is harmless.
	openOn(t, k, c.TenantID)
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close after expiry: %v", err)
	}
}

// failingPresence is Redis being down.
type failingPresence struct{ Presence }

func (failingPresence) Online(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]bool, error) {
	return nil, errors.New("redis: connection refused")
}

// With Redis down the admin still gets the list (and so can still
// revoke): runners this process holds are online, the rest are unknown.
func TestListDegradesWithoutPresence(t *testing.T) {
	k := newKitWithPresence(t, failingPresence{NewMemoryPresence()}, Options{})
	c := k.tenant()
	ctx := context.Background()
	k.connectFake(c, NewRunner{Name: "here"}, proto.HelloParams{})
	k.register(c, NewRunner{Name: "elsewhere"})
	if _, err := k.svc.CreateRegistrationToken(ctx, c, NewRunner{Name: "waiting"}); err != nil {
		t.Fatal(err)
	}
	rows, err := k.svc.List(ctx, c)
	if err != nil {
		t.Fatalf("List failed because presence did: %v", err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Name] = r.State
	}
	if got["here"] != StateOnline || got["elsewhere"] != StateUnknown || got["waiting"] != "pending" {
		t.Fatalf("states = %v", got)
	}
	if text := FormatRunners(rows); !strings.Contains(text, "elsewhere: unknown") {
		t.Fatalf("listing:\n%s", text)
	}
	if _, err := k.svc.Revoke(ctx, c, "elsewhere"); err != nil {
		t.Fatalf("Revoke with presence down: %v", err)
	}
}

// /runner/... is the runner protocol's URL space, so no workspace may
// take "runner" as its slug and shadow it under /{slug}/.
func TestRunnerIsAReservedSlug(t *testing.T) {
	if models.IsValidSlug("runner") {
		t.Fatal(`"runner" is accepted as a workspace slug`)
	}
	if got := models.SanitizeSlug("runner", "T123"); got == "runner" {
		t.Fatalf("a workspace named runner was given the slug %q", got)
	}
}
