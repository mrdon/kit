package invoices

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// identityFor decides how a person's call reaches the core:
//
//  1. they connected their own invoicing account: their OAuth token;
//  2. they haven't, and the workspace allows it: Kit's API key asserting
//     their Slack id (the fallback while people connect);
//  3. otherwise: no call; the text asks them to connect.
//
// A connection that died (ErrReconnect at refresh time) is caught where the
// call is made, not here: it is never silently swapped for an assertion.
func (a *App) identityFor(ctx context.Context, inv invocation, cfg *Config) (Identity, string) {
	id := inv.Identity
	if inv.UserID != uuid.Nil {
		ok, err := a.hasUserToken(ctx, inv.TenantID, inv.UserID, coreBase(cfg.BaseURL))
		if err != nil {
			slog.Warn("invoices: checking connection", "tenant_id", inv.TenantID, "error", err)
			return id, "Couldn't check your invoicing connection; try again in a moment."
		}
		if ok {
			id.Tokens = a.tokensFor(inv.TenantID, inv.UserID, cfg.BaseURL)
			return id, ""
		}
	}
	if cfg.AllowAssertedIdentity && id.SlackUserID != "" {
		return id, ""
	}
	if inv.UserID == uuid.Nil {
		return id, "The invoicing core only acts for a person signed in to Kit; this caller is not one."
	}
	lead := "The person hasn't connected their invoicing account yet. "
	if !cfg.AllowAssertedIdentity {
		lead = "The person hasn't connected their invoicing account yet, and this workspace requires it. "
	}
	return id, a.connectText(ctx, inv.TenantID, lead)
}

// connectText tells the person how to connect, with their link.
func (a *App) connectText(ctx context.Context, tenantID uuid.UUID, lead string) string {
	link, err := a.connectURL(ctx, tenantID)
	if err != nil {
		slog.Warn("invoices: building connect link", "tenant_id", tenantID, "error", err)
		return lead + "Ask Kit for the invoicing connect link (invoices_connect)."
	}
	return lead + "Give the person this link to connect once (they sign in to the invoicing core and choose " +
		"what Kit may do for them): " + link + "\nNothing was sent to the core."
}

// callFailureText explains a failure that happened before the core could
// answer: no connection, or one that just ended.
func (a *App) callFailureText(ctx context.Context, tenantID uuid.UUID, err error) (string, bool) {
	switch {
	case errors.Is(err, ErrReconnect):
		return a.connectText(ctx, tenantID, "The person's invoicing connection has ended (it was revoked, "+
			"reached its time limit, or was cut off by the core for safety), so Kit forgot it. "), true
	case errors.Is(err, ErrNotConnected):
		return a.connectText(ctx, tenantID, "The person isn't connected to the invoicing core. "), true
	}
	return "", false
}

// Kit's own tools for the connection (not core operations).
const (
	toolConnect    = "invoices_connect"
	toolDisconnect = "invoices_disconnect"
)

func isLocalTool(name string) bool { return name == toolConnect || name == toolDisconnect }

// runLocalTool runs invoices_connect or invoices_disconnect for inv.
func (a *App) runLocalTool(ctx context.Context, inv invocation, tool string) outcome {
	if inv.UserID == uuid.Nil {
		return outcome{Text: "Only a person signed in to Kit can connect an invoicing account.", Failed: true}
	}
	cfg, err := a.LoadConfig(ctx, inv.TenantID)
	if err != nil {
		return outcome{Text: notConnectedText(err), Failed: true}
	}
	if tool == toolDisconnect {
		return a.runDisconnect(ctx, inv)
	}
	connected, err := a.hasUserToken(ctx, inv.TenantID, inv.UserID, coreBase(cfg.BaseURL))
	if err != nil {
		return outcome{Text: "Couldn't check the invoicing connection; try again in a moment.", Failed: true}
	}
	var b strings.Builder
	if connected {
		b.WriteString("The person is connected: Kit acts as them in the invoicing core, within what they allowed " +
			"when connecting. To change what Kit may do, they connect again; to stop, use invoices_disconnect. ")
	} else {
		b.WriteString("The person is not connected yet. ")
		if cfg.AllowAssertedIdentity {
			b.WriteString("Until they connect, Kit vouches for their Slack identity instead. ")
		}
	}
	return outcome{Text: a.connectText(ctx, inv.TenantID, b.String())}
}

func (a *App) runDisconnect(ctx context.Context, inv invocation) outcome {
	had, err := a.disconnect(ctx, inv.TenantID, inv.UserID)
	switch {
	case !had && err == nil:
		return outcome{Text: "The person had no invoicing connection; nothing to disconnect."}
	case had && err != nil:
		return outcome{Text: "Kit forgot the person's invoicing connection, but couldn't confirm the invoicing core " +
			"revoked it. They can also revoke it on the core's Connections page."}
	case err != nil:
		return outcome{Text: "Couldn't disconnect: " + err.Error(), Failed: true}
	}
	return outcome{Text: "Disconnected: the invoicing core revoked Kit's access for this person and Kit forgot it."}
}
