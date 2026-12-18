package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// approvalNotice is what Kit knows about a pending approval, from either
// the synchronous pending_approval answer or the approval.requested webhook.
type approvalNotice struct {
	ApprovalID          string
	ApprovalURL         string
	Message             string
	Op                  string
	ApproverPrincipalID string
	ApproverRole        string
	ExpiresAt           string
	OnApprove           string
	InvoiceID           string
}

// cardOrigin is who asked and where, when Kit made the request.
type cardOrigin struct {
	RequesterUserID uuid.UUID
	Channel         string
	ThreadTS        string
}

// approver is one person who can decide, as far as Kit can tell. The core
// checks on its own page whether whoever opens it may decide.
type approver struct {
	Name        string
	SlackUserID string
	UserID      uuid.UUID
}

func approvalRef(id string) string { return "approval:" + id }

// onPending handles a pending_approval answer to a tool call: make sure the
// approver has a card and the link, then tell the model what to say.
func (a *App) onPending(ctx context.Context, inv invocation, cfg *Config, client *Client, spec toolSpec, input json.RawMessage, ce *Error) string {
	n := approvalNotice{
		ApprovalID: ce.ApprovalID, ApprovalURL: ce.ApprovalURL, Message: ce.Message, Op: spec.Op,
		ApproverPrincipalID: ce.Detail("approver_principal_id"), ApproverRole: ce.Detail("approver_role"),
		ExpiresAt: ce.Detail("expires_at"), OnApprove: ce.Detail("on_approve"), InvoiceID: inputString(input, "invoice_id"),
	}
	origin := cardOrigin{RequesterUserID: inv.UserID, Channel: inv.Channel, ThreadTS: inv.ThreadTS}
	approvers, err := a.ensureApprovalCard(ctx, inv.TenantID, cfg, client, inv.Identity, n, origin)
	if err != nil {
		slog.Warn("invoices: posting approval card", "tenant_id", inv.TenantID, "approval_id", n.ApprovalID, "error", err)
	}
	return pendingText(n, approvers, err == nil)
}

// pendingText is the model's instructions for a pending approval.
func pendingText(n approvalNotice, approvers []approver, carded bool) string {
	var b strings.Builder
	b.WriteString("PENDING APPROVAL: nothing has happened yet. " + n.Message + "\n")
	fmt.Fprintf(&b, "Who must approve: %s\n", approverLabel(n, approvers))
	fmt.Fprintf(&b, "Approval page: %s\n", n.ApprovalURL)
	writeIf(&b, "Expires", n.ExpiresAt)
	if n.OnApprove == "execute" {
		b.WriteString("Once approved, the core runs it automatically; nobody needs to ask again.\n")
	}
	if carded {
		b.WriteString("Kit has put a card in the approver's Kit stack and sent them the link.\n")
	}
	b.WriteString("Tell the person who must approve and give them the approval page link. Don't retry or work " +
		"around it; invoices_get_approval or invoices_wait_for_approval reports the decision.")
	return b.String()
}

func approverLabel(n approvalNotice, approvers []approver) string {
	names := make([]string, 0, len(approvers))
	for _, ap := range approvers {
		names = append(names, ap.Name)
	}
	if len(names) > 0 {
		return strings.Join(names, ", ")
	}
	if n.ApproverRole != "" {
		return "anyone with the " + n.ApproverRole + " role in the invoicing core"
	}
	return "the approver named on the approval page"
}

// ensureApprovalCard posts one decision card per approval. The row is
// claimed first, so the synchronous answer and the approval.requested
// webhook can't both post one; the later of the two only fills in the
// Slack thread if it knows it.
func (a *App) ensureApprovalCard(ctx context.Context, tenantID uuid.UUID, cfg *Config, client *Client,
	actAs Identity, n approvalNotice, origin cardOrigin,
) ([]approver, error) {
	if n.ApprovalID == "" || n.ApprovalURL == "" {
		return nil, errors.New("pending approval without an approval id or link")
	}
	row := cardRow{Ref: approvalRef(n.ApprovalID), InvoiceID: n.InvoiceID, ApprovalURL: n.ApprovalURL,
		Summary: n.Message, Origin: origin}
	claimed, err := claimCard(ctx, a.pool, tenantID, row)
	if err != nil {
		return nil, err
	}
	approvers := a.resolveApprovers(ctx, tenantID, cfg, client, actAs, n)
	if !claimed {
		return approvers, attachOrigin(ctx, a.pool, tenantID, row)
	}
	if a.cards == nil {
		return approvers, nil
	}
	in := CardInput{Title: "Approval needed: " + humanOp(n.Op), Body: approvalCardBody(n, approvers)}
	for _, ap := range approvers {
		if ap.UserID != uuid.Nil {
			in.UserIDs = append(in.UserIDs, ap.UserID)
		}
	}
	if len(in.UserIDs) == 0 {
		in.Roles = []string{models.RoleAdmin}
	}
	// The card leaves the stack when the approval would expire in the core,
	// even if no approval.decided ever reaches Kit.
	if exp, err := time.Parse(time.RFC3339, n.ExpiresAt); err == nil {
		in.ExpiresAt = &exp
	}
	posted, err := a.postClaimedCard(ctx, tenantID, row.Ref, func() (uuid.UUID, error) {
		return a.cards.CreateApprovalCard(ctx, tenantID, in)
	})
	if err != nil {
		return approvers, fmt.Errorf("creating approval card: %w", err)
	}
	if posted {
		a.dmApprovers(ctx, tenantID, n, approvers)
	}
	return approvers, nil
}

// postClaimedCard creates the card for a ref this call claimed and records
// it. If creating fails, the claim is released so a later attempt can post
// it. If the row was closed while the card was being created (the decision
// or upload arrived meanwhile), the new card is closed straight away and
// posted is false.
func (a *App) postClaimedCard(ctx context.Context, tenantID uuid.UUID, ref string,
	create func() (uuid.UUID, error),
) (bool, error) {
	cardID, err := create()
	if err != nil {
		releaseClaim(ctx, a.pool, tenantID, ref)
		return false, err
	}
	closed, err := setCardID(ctx, a.pool, tenantID, ref, cardID)
	if err != nil {
		return false, err
	}
	if !closed {
		return true, nil
	}
	if err := a.cards.CloseCard(ctx, tenantID, cardID, "Already settled in the invoicing core."); err != nil {
		return false, fmt.Errorf("closing settled card: %w", err)
	}
	return false, nil
}

func approvalCardBody(n approvalNotice, approvers []approver) string {
	var b strings.Builder
	b.WriteString(n.Message + "\n\n")
	fmt.Fprintf(&b, "**Who decides:** %s\n\n", approverLabel(n, approvers))
	if n.ExpiresAt != "" {
		fmt.Fprintf(&b, "**Expires:** %s\n\n", n.ExpiresAt)
	}
	fmt.Fprintf(&b, "**[Open the approval page →](%s)**\n\n", n.ApprovalURL)
	b.WriteString("Kit can't approve for you: you decide on the invoicing core's own page, which shows the totals " +
		"and checks who you are. This card closes itself when the core reports the decision.")
	return b.String()
}

func (a *App) dmApprovers(ctx context.Context, tenantID uuid.UUID, n approvalNotice, approvers []approver) {
	if a.notifier == nil {
		return
	}
	text := "*Approval needed:* " + n.Message + "\n<" + n.ApprovalURL + "|Open the approval page>"
	for _, ap := range approvers {
		if ap.SlackUserID == "" {
			continue
		}
		if err := a.notifier.DM(ctx, tenantID, ap.SlackUserID, text); err != nil {
			slog.Warn("invoices: DM to approver failed", "tenant_id", tenantID, "error", err)
		}
	}
}

// resolveApprovers asks the core who the approver is (list_principals with
// their Slack identities) and maps them to Kit users. Kit does not decide
// who may approve; this only chooses whose stack the pointer card lands in.
// When the core can't say (the acting user may not read the user list),
// the configured owner gets it.
func (a *App) resolveApprovers(ctx context.Context, tenantID uuid.UUID, cfg *Config, client *Client,
	actAs Identity, n approvalNotice,
) []approver {
	var out []approver
	principals, err := listPrincipals(ctx, client, actAs)
	if err != nil {
		slog.Info("invoices: could not list principals to find the approver", "tenant_id", tenantID, "error", err)
	}
	for _, p := range principals {
		if !p.isApprover(n) {
			continue
		}
		out = append(out, a.kitApprover(ctx, tenantID, p.Name, p.slackID()))
	}
	if len(out) == 0 && cfg != nil && cfg.OwnerSlackUserID != "" {
		out = append(out, a.kitApprover(ctx, tenantID, "the owner", cfg.OwnerSlackUserID))
	}
	return out
}

func (a *App) kitApprover(ctx context.Context, tenantID uuid.UUID, name, slackID string) approver {
	ap := approver{Name: name, SlackUserID: slackID}
	if slackID == "" || a.pool == nil {
		return ap
	}
	u, err := models.GetUserBySlackID(ctx, a.pool, tenantID, slackID)
	if err == nil && u != nil {
		ap.UserID = u.ID
	}
	return ap
}

// principal is one entry of the core's list_principals.
type principal struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Role       string `json:"role"`
	Status     string `json:"status"`
	Identities []struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
	} `json:"identities"`
}

func (p principal) isApprover(n approvalNotice) bool {
	if p.Status != "" && p.Status != "active" {
		return false
	}
	if n.ApproverPrincipalID != "" {
		return p.ID == n.ApproverPrincipalID
	}
	role := n.ApproverRole
	if role == "" {
		role = "owner"
	}
	return p.Role == role
}

func (p principal) slackID() string {
	for _, id := range p.Identities {
		if id.Provider == "slack" {
			return id.Subject
		}
	}
	return ""
}

func listPrincipals(ctx context.Context, client *Client, actAs Identity) ([]principal, error) {
	res, err := client.Call(ctx, actAs, "list_principals", false, struct{}{}, CallOptions{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Principals []principal `json:"principals"`
	}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		return nil, fmt.Errorf("decoding list_principals: %w", err)
	}
	return out.Principals, nil
}

// humanOp turns an operation name into words for a card title.
func humanOp(op string) string {
	if op == "" {
		return "an invoicing action"
	}
	return strings.ReplaceAll(op, "_", " ")
}

func inputString(input json.RawMessage, key string) string {
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
