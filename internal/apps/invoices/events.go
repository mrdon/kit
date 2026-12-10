package invoices

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
)

// eventData is the union of the payload fields Kit reads. Payloads carry
// ids and amounts in cents, never names or computed text beyond that.
type eventData struct {
	ApprovalID          string `json:"approval_id"`
	ApprovalURL         string `json:"approval_url"`
	Op                  string `json:"op"`
	Reason              string `json:"reason"`
	Status              string `json:"status"`
	ApproverPrincipalID string `json:"approver_principal_id"`
	ApproverRole        string `json:"approver_role"`
	ExpiresAt           string `json:"expires_at"`
	InvoiceID           string `json:"invoice_id"`
	Number              string `json:"number"`
	CustomerID          string `json:"customer_id"`
	TotalCents          *int64 `json:"total_cents"`
	BalanceCents        *int64 `json:"balance_cents"`
	AmountCents         *int64 `json:"amount_cents"`
	Method              string `json:"method"`
	Reference           string `json:"reference"`
	FailureReason       string `json:"failure_reason"`
	DocumentType        string `json:"document_type"`
	Type                string `json:"type"`
}

// handleEvent routes one verified, first-seen event. Unknown types are
// acknowledged and ignored, so the core can add events without breaking
// Kit.
func (a *App) handleEvent(ctx context.Context, tenantID uuid.UUID, cfg *Config, env envelope) error {
	var d eventData
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &d); err != nil {
			return fmt.Errorf("decoding %s payload: %w", env.Type, err)
		}
	}
	switch env.Type {
	case "approval.requested":
		return a.onApprovalRequested(ctx, tenantID, cfg, d)
	case "approval.decided":
		return a.onApprovalDecided(ctx, tenantID, d)
	case "invoice.issued":
		a.onInvoiceIssued(ctx, tenantID, cfg, d)
	case "invoice.paid":
		a.notifyChannel(ctx, tenantID, cfg, fmt.Sprintf("Invoice %s is paid%s.", invoiceLabel(d), balanceNote(d)))
	case "payment.recorded":
		a.notifyChannel(ctx, tenantID, cfg, fmt.Sprintf("Payment recorded: %s by %s%s.",
			cents(d.AmountCents), firstNonEmpty(d.Method, "unknown method"), refNote(d.Reference)))
	case "payment.failed":
		return a.onPaymentFailed(ctx, tenantID, cfg, d)
	case "invoice.awaiting_customer":
		return a.onAwaitingCustomer(ctx, tenantID, cfg, d)
	case "customer.document_uploaded":
		return a.onDocumentUploaded(ctx, tenantID, cfg, d)
	default:
		slog.Debug("invoices: ignoring webhook event", "tenant_id", tenantID, "event_type", env.Type)
	}
	return nil
}

// backgroundIdentity is who Kit acts as when no person is in the loop: the
// configured owner, through a headless agent. Empty when no owner is set.
func backgroundIdentity(cfg *Config, label string) Identity {
	return Identity{SlackUserID: cfg.OwnerSlackUserID, AgentLabel: label, AgentKind: KindHeadless}
}

func (a *App) onApprovalRequested(ctx context.Context, tenantID uuid.UUID, cfg *Config, d eventData) error {
	n := approvalNotice{
		ApprovalID: d.ApprovalID, ApprovalURL: d.ApprovalURL, Op: d.Op,
		Message:             "This needs approval: " + firstNonEmpty(d.Reason, humanOp(d.Op)),
		ApproverPrincipalID: d.ApproverPrincipalID, ApproverRole: d.ApproverRole, ExpiresAt: d.ExpiresAt,
	}
	_, err := a.ensureApprovalCardAs(ctx, tenantID, cfg, n)
	return err
}

// ensureApprovalCardAs is ensureApprovalCard for a webhook: there is no
// requester in the loop, so approvers are looked up as the configured
// owner, and with no owner configured the card goes to Kit admins.
func (a *App) ensureApprovalCardAs(ctx context.Context, tenantID uuid.UUID, cfg *Config, n approvalNotice) ([]approver, error) {
	client := NewClient(cfg.BaseURL, cfg.APIKey, a.httpClient)
	return a.ensureApprovalCard(ctx, tenantID, cfg, client, backgroundIdentity(cfg, AgentWebhooks), n, cardOrigin{})
}

func (a *App) onApprovalDecided(ctx context.Context, tenantID uuid.UUID, d eventData) error {
	if d.ApprovalID == "" {
		return nil
	}
	ref := approvalRef(d.ApprovalID)
	// Delivered before its approval.requested: record it as settled so the
	// late request posts no card that nothing would ever close.
	if tomb, err := claimClosed(ctx, a.pool, tenantID, ref); err != nil || tomb {
		return err
	}
	row, first, err := a.closeRef(ctx, tenantID, ref, "Decided in the invoicing core: "+firstNonEmpty(d.Status, "closed")+".")
	if row == nil || !first {
		return err
	}
	msg := fmt.Sprintf("The approval for %q was *%s*.", strings.TrimPrefix(row.Summary, "This needs approval: "),
		firstNonEmpty(d.Status, "closed"))
	if d.Status == "approved" {
		msg += " The core runs it now if it was set to run on approval."
	}
	a.tellRequester(ctx, tenantID, row, msg)
	return err
}

// closeRef marks ref closed, then closes its card. The row is stamped first
// and re-read after, so a card being created at the same moment is either
// seen here or sees the stamp (postClaimedCard). Closing the card is
// idempotent, so a redelivery after a failed close tries again; first says
// whether this call did the stamping, so people are told only once.
func (a *App) closeRef(ctx context.Context, tenantID uuid.UUID, ref, note string) (*cardRow, bool, error) {
	first, err := markClosed(ctx, a.pool, tenantID, ref)
	if err != nil {
		return nil, false, err
	}
	row, err := getCardRow(ctx, a.pool, tenantID, ref)
	if err != nil || row == nil {
		return nil, false, err
	}
	if row.CardID != uuid.Nil && a.cards != nil {
		if err := a.cards.CloseCard(ctx, tenantID, row.CardID, note); err != nil {
			return row, first, fmt.Errorf("closing card for %s: %w", ref, err)
		}
	}
	return row, first, nil
}

// tellRequester reports back in the thread the request came from, or by
// DM when Kit knows who asked but not where.
func (a *App) tellRequester(ctx context.Context, tenantID uuid.UUID, row *cardRow, msg string) {
	if a.notifier == nil {
		return
	}
	var err error
	switch {
	case row.Origin.Channel != "":
		err = a.notifier.Post(ctx, tenantID, row.Origin.Channel, row.Origin.ThreadTS, msg)
	case row.Origin.RequesterUserID != uuid.Nil:
		u, uerr := models.GetUserByID(ctx, a.pool, tenantID, row.Origin.RequesterUserID)
		if uerr != nil || u == nil || u.SlackUserID == "" {
			return
		}
		err = a.notifier.DM(ctx, tenantID, u.SlackUserID, msg)
	}
	if err != nil {
		slog.Warn("invoices: telling requester", "tenant_id", tenantID, "error", err)
	}
}

func (a *App) onInvoiceIssued(ctx context.Context, tenantID uuid.UUID, cfg *Config, d eventData) {
	msg := fmt.Sprintf("Invoice %s was issued (total %s).", invoiceLabel(d), cents(d.TotalCents))
	a.notifyChannel(ctx, tenantID, cfg, msg)
	if d.InvoiceID == "" {
		return
	}
	rows, err := cardRowsForInvoice(ctx, a.pool, tenantID, d.InvoiceID)
	if err != nil {
		slog.Warn("invoices: finding threads for issued invoice", "tenant_id", tenantID, "error", err)
		return
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Ref, "approval:") {
			a.tellRequester(ctx, tenantID, r, msg)
		}
	}
}

func (a *App) onPaymentFailed(ctx context.Context, tenantID uuid.UUID, cfg *Config, d eventData) error {
	body := fmt.Sprintf("A %s payment of %s failed: %s.", firstNonEmpty(d.Method, "provider"), cents(d.AmountCents),
		firstNonEmpty(d.FailureReason, "no reason given"))
	if d.InvoiceID != "" {
		body += " Invoice id: " + d.InvoiceID + "."
	}
	// The card first: if it fails the core retries, and the channel notice
	// (sent last) isn't posted once per attempt.
	if a.cards != nil {
		_, err := a.cards.CreateBriefing(ctx, tenantID, CardInput{
			Title: "Invoice payment failed", Body: body + "\n\nAsk Kit about it, or open the invoicing core.",
			Roles: []string{models.RoleAdmin}, Severity: "important",
		})
		if err != nil {
			return fmt.Errorf("creating payment-failed card: %w", err)
		}
	}
	a.notifyChannel(ctx, tenantID, cfg, body)
	return nil
}

func (a *App) onAwaitingCustomer(ctx context.Context, tenantID uuid.UUID, cfg *Config, d eventData) error {
	if d.InvoiceID == "" {
		return nil
	}
	body := fmt.Sprintf("Invoice %s is waiting on the customer for a document (%s). It goes ahead once they upload it.",
		invoiceLabel(d), firstNonEmpty(d.DocumentType, "document"))
	row := cardRow{Ref: "awaiting:" + d.InvoiceID, InvoiceID: d.InvoiceID, Summary: body}
	claimed, err := claimCard(ctx, a.pool, tenantID, row)
	if err != nil {
		return err
	}
	if claimed && a.cards != nil {
		_, err = a.postClaimedCard(ctx, tenantID, row.Ref, func() (uuid.UUID, error) {
			return a.cards.CreateBriefing(ctx, tenantID, CardInput{
				Title: "Waiting on a customer document", Body: body, Roles: []string{models.RoleAdmin}, Severity: "notable",
			})
		})
		if err != nil {
			return fmt.Errorf("creating awaiting-customer card: %w", err)
		}
	}
	// Last, so a failed attempt that the core retries doesn't post it twice.
	a.notifyChannel(ctx, tenantID, cfg, body)
	return nil
}

func (a *App) onDocumentUploaded(ctx context.Context, tenantID uuid.UUID, cfg *Config, d eventData) error {
	if d.InvoiceID != "" {
		if _, _, err := a.closeRef(ctx, tenantID, "awaiting:"+d.InvoiceID, "The customer uploaded the document."); err != nil {
			return err
		}
	}
	a.notifyChannel(ctx, tenantID, cfg, fmt.Sprintf("A customer uploaded a %s.", firstNonEmpty(d.Type, "document")))
	return nil
}

// notifyChannel posts to the tenant's notification channel, if one is set.
func (a *App) notifyChannel(ctx context.Context, tenantID uuid.UUID, cfg *Config, text string) {
	if a.notifier == nil || cfg == nil || cfg.NotifyChannel == "" {
		return
	}
	if err := a.notifier.Post(ctx, tenantID, cfg.NotifyChannel, "", text); err != nil {
		slog.Warn("invoices: channel notice failed", "tenant_id", tenantID, "error", err)
	}
}

func invoiceLabel(d eventData) string {
	if d.Number != "" {
		return d.Number
	}
	return firstNonEmpty(d.InvoiceID, "(unknown)")
}

func balanceNote(d eventData) string {
	if d.BalanceCents == nil || *d.BalanceCents == 0 {
		return ""
	}
	return " (balance " + cents(d.BalanceCents) + ")"
}

func refNote(ref string) string {
	if ref == "" {
		return ""
	}
	return ", ref " + ref
}

// cents formats an amount the core computed. Formatting only: Kit never
// adds, splits or rounds money.
func cents(v *int64) string {
	if v == nil {
		return "an unknown amount"
	}
	n := *v
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	return fmt.Sprintf("%s$%d.%02d", sign, n/100, n%100)
}
