package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/tools/approval"
	"github.com/mrdon/kit/internal/web"
)

// snapshotToolPolicies builds a static snapshot of tool-name ->
// DefaultPolicy by constructing a throwaway non-admin registry at
// startup. DefaultPolicy is set on each Def by its registering
// package, so it's independent of the caller — we only need one
// snapshot. Tools registered only for admins aren't in this map, but
// no admin-only tool is expected to be PolicyGate in MVP (admins
// already have broad privileges; gating is for operations that cross
// a trust boundary regardless of who invokes them).
//
// Tools that never set DefaultPolicy are
// implicitly PolicyAllow — safe to miss here.
func snapshotToolPolicies(ctx context.Context) map[string]tools.Policy {
	policies, _ := snapshotTools(ctx)
	return policies
}

// snapshotTools reads, from a registry built for a throwaway admin caller,
// every tool's default policy and which tools build an approval card of
// their own. A tool an app registers only for some callers (send_email: only
// for someone with a mailbox) is absent from that registry, so each such app
// adds a registry of its own here. A tool missing from all is treated as
// gated by toolPolicyLookup.
func snapshotTools(ctx context.Context) (policies map[string]tools.Policy, ownCard map[string]bool) {
	reg := tools.NewRegistry(ctx, &services.Caller{IsAdmin: true}, false)
	policies, ownCard = reg.Policies(), reg.OwnCardTools()
	mail := email.SnapshotRegistry(ctx)
	maps.Copy(policies, mail.Policies())
	maps.Copy(ownCard, mail.OwnCardTools())
	return policies, ownCard
}

// toolPolicyLookup is the card service's view of tool policies. It fails
// closed: a name the snapshot does not know is PolicyGate, never
// PolicyAllow, so a card option naming a tool the snapshot missed can
// never be resolved by the agent or MCP that wrote it. Gating a tool that
// is in fact harmless only means its card needs a person's tap.
func toolPolicyLookup(static map[string]tools.Policy) func(string) tools.Policy {
	return func(name string) tools.Policy {
		if p, ok := static[name]; ok {
			return p
		}
		return tools.PolicyGate
	}
}

// buildResolveToolExecutor returns the callback CardService invokes
// when a user approves a gated decision option. It builds a
// per-caller tools.Registry, constructs an ExecContext with
// approval.WithToken attached to ctx, and dispatches the tool through
// the normal Registry.ExecuteWithResult path. The approval token
// makes the PolicyGate check pass; the resolve token threads through
// to the handler as the idempotency key.
//
// The call runs as the approver, whoever asked for it. When the card was
// filed by a named agent's run (its origin job is an agent_task), the
// Slack client posts under that agent's name and icon, so a post a person
// approved still reads as the agent's; otherwise it is the plain bot.
//
// We load tenant + user from the pool to populate ExecContext.
// Session is nil — handlers for PolicyGate tools shouldn't depend on
// per-session state (they're approved one-shots). If a future gated
// tool needs a session for logging, introduce a synthetic resolve
// session at that point.
func buildResolveToolExecutor(pool *pgxpool.Pool, svc *services.Services, enc *crypto.Encryptor, fetcher *web.Fetcher, llm *anthropic.Client) func(
	ctx context.Context, caller *services.Caller,
	cardID, resolveToken uuid.UUID,
	toolName string, toolArguments json.RawMessage,
) (string, bool, error) {
	return func(
		ctx context.Context, caller *services.Caller,
		cardID, resolveToken uuid.UUID,
		toolName string, toolArguments json.RawMessage,
	) (string, bool, error) {
		tenant, err := models.GetTenantByID(ctx, pool, caller.TenantID)
		if err != nil {
			return "", false, fmt.Errorf("loading tenant: %w", err)
		}
		if tenant == nil {
			return "", false, fmt.Errorf("tenant %s not found", caller.TenantID)
		}
		user, err := models.GetUserByID(ctx, pool, caller.TenantID, caller.UserID)
		if err != nil {
			return "", false, fmt.Errorf("loading user: %w", err)
		}
		if user == nil {
			return "", false, fmt.Errorf("user %s not found", caller.UserID)
		}

		// Attach approval token BEFORE building the registry so any
		// tool that inspects ctx (future gate operations should) sees
		// the approval marker too.
		approvedCtx := approval.WithToken(ctx, approval.Mint(cardID, resolveToken))
		// An approved tool may call the model (read_attachment, a poster
		// tool): on the tenant's Anthropic key, like any other of its work.
		approvedCtx = llmkeys.Stamp(approvedCtx, pool, enc, caller.TenantID)

		botToken, err := enc.Decrypt(tenant.BotToken)
		if err != nil {
			return "", false, fmt.Errorf("decrypting bot token: %w", err)
		}

		reg := tools.NewRegistry(approvedCtx, caller, false /* not bot-initiated */)
		ec := &tools.ExecContext{
			Ctx:     approvedCtx,
			Pool:    pool,
			Slack:   agents.PersonaForCard(ctx, caller.TenantID, cardID, kitslack.NewClient(botToken)),
			Fetcher: fetcher,
			Tenant:  tenant,
			User:    user,
			Svc:     svc,
			LLM:     llm,
			// Session intentionally nil — see comment above.
		}
		res, err := reg.ExecuteWithResult(ec, toolName, toolArguments)
		if err != nil {
			slog.Warn("gated tool execution failed", "tool", toolName, "card_id", cardID, "error", err)
			return "", res.Halted, err
		}
		return res.Output, res.Halted, nil
	}
}
