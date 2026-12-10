package invoices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// cardRow is one app_invoices_cards row: a card Kit posted for something
// the core told it about.
type cardRow struct {
	Ref         string
	CardID      uuid.UUID // uuid.Nil until the card exists
	InvoiceID   string
	ApprovalURL string
	Summary     string
	Origin      cardOrigin
	Closed      bool
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// claimCard inserts the row if no row for ref exists. It reports whether
// this call claimed it; only the claimer posts the card.
func claimCard(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, r cardRow) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO app_invoices_cards
			(tenant_id, ref, invoice_id, approval_url, summary, requester_user_id, origin_channel, origin_thread_ts)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant_id, ref) DO NOTHING`,
		tenantID, r.Ref, r.InvoiceID, r.ApprovalURL, r.Summary, nullUUID(r.Origin.RequesterUserID),
		r.Origin.Channel, r.Origin.ThreadTS)
	if err != nil {
		return false, fmt.Errorf("claiming invoices card %s: %w", r.Ref, err)
	}
	return tag.RowsAffected() == 1, nil
}

// attachOrigin fills in the requester, thread and invoice on a row another
// path claimed first (the webhook can beat the synchronous answer).
func attachOrigin(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, r cardRow) error {
	if r.Origin.Channel == "" && r.Origin.RequesterUserID == uuid.Nil && r.InvoiceID == "" {
		return nil
	}
	_, err := pool.Exec(ctx, `
		UPDATE app_invoices_cards
		SET requester_user_id = COALESCE(requester_user_id, $3),
		    origin_channel   = CASE WHEN origin_channel = '' THEN $4 ELSE origin_channel END,
		    origin_thread_ts = CASE WHEN origin_thread_ts = '' THEN $5 ELSE origin_thread_ts END,
		    invoice_id       = CASE WHEN invoice_id = '' THEN $6 ELSE invoice_id END
		WHERE tenant_id = $1 AND ref = $2`,
		tenantID, r.Ref, nullUUID(r.Origin.RequesterUserID), r.Origin.Channel, r.Origin.ThreadTS, r.InvoiceID)
	if err != nil {
		return fmt.Errorf("attaching origin to invoices card %s: %w", r.Ref, err)
	}
	return nil
}

// setCardID records the card posted for ref. It reports whether the row was
// already closed: a decision that landed while the card was being created
// found no card to close, so the caller must close it.
func setCardID(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, ref string, cardID uuid.UUID) (bool, error) {
	var closed bool
	err := pool.QueryRow(ctx, `UPDATE app_invoices_cards SET card_id = $3 WHERE tenant_id = $1 AND ref = $2
		RETURNING closed_at IS NOT NULL`, tenantID, ref, cardID).Scan(&closed)
	if err != nil {
		return false, fmt.Errorf("recording card for %s: %w", ref, err)
	}
	return closed, nil
}

// releaseClaim drops a claim whose card was never posted, so the next
// attempt (the core's webhook retry, or the webhook after a failed
// synchronous try) can post it instead of finding the ref taken forever.
// A closed row stays: it records that there is nothing left to post.
func releaseClaim(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, ref string) {
	_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM app_invoices_cards
		WHERE tenant_id = $1 AND ref = $2 AND card_id IS NULL AND closed_at IS NULL`, tenantID, ref)
	if err != nil {
		slog.Warn("invoices: releasing card claim", "tenant_id", tenantID, "ref", ref, "error", err)
	}
}

// claimClosed records ref as settled when no row exists yet (a decision
// delivered before its request), so a late request posts no card. It
// reports whether it inserted the row.
func claimClosed(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, ref string) (bool, error) {
	tag, err := pool.Exec(ctx, `INSERT INTO app_invoices_cards (tenant_id, ref, closed_at)
		VALUES ($1, $2, NOW()) ON CONFLICT (tenant_id, ref) DO NOTHING`, tenantID, ref)
	if err != nil {
		return false, fmt.Errorf("recording settled %s: %w", ref, err)
	}
	return tag.RowsAffected() == 1, nil
}

const cardCols = `ref, card_id, invoice_id, approval_url, summary, requester_user_id,
	origin_channel, origin_thread_ts, closed_at IS NOT NULL`

func scanCardRow(row pgx.Row) (*cardRow, error) {
	var r cardRow
	var cardID, requester *uuid.UUID
	err := row.Scan(&r.Ref, &cardID, &r.InvoiceID, &r.ApprovalURL, &r.Summary, &requester,
		&r.Origin.Channel, &r.Origin.ThreadTS, &r.Closed)
	if err != nil {
		return nil, err
	}
	if cardID != nil {
		r.CardID = *cardID
	}
	if requester != nil {
		r.Origin.RequesterUserID = *requester
	}
	return &r, nil
}

// getCardRow loads the row for ref, or nil.
func getCardRow(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, ref string) (*cardRow, error) {
	r, err := scanCardRow(pool.QueryRow(ctx,
		`SELECT `+cardCols+` FROM app_invoices_cards WHERE tenant_id = $1 AND ref = $2`, tenantID, ref))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // not found is not an error
	}
	if err != nil {
		return nil, fmt.Errorf("loading invoices card %s: %w", ref, err)
	}
	return r, nil
}

// cardRowsForInvoice lists the rows tied to an invoice (its approval and
// any awaiting-customer card).
func cardRowsForInvoice(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, invoiceID string) ([]*cardRow, error) {
	rows, err := pool.Query(ctx, `SELECT `+cardCols+` FROM app_invoices_cards
		WHERE tenant_id = $1 AND invoice_id = $2 ORDER BY created_at`, tenantID, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("listing invoices cards for %s: %w", invoiceID, err)
	}
	defer rows.Close()
	var out []*cardRow
	for rows.Next() {
		r, err := scanCardRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning invoices card: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// markClosed stamps the row closed. It reports whether this call closed
// it, so a repeated event doesn't close the card twice.
func markClosed(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, ref string) (bool, error) {
	tag, err := pool.Exec(ctx, `UPDATE app_invoices_cards SET closed_at = NOW()
		WHERE tenant_id = $1 AND ref = $2 AND closed_at IS NULL`, tenantID, ref)
	if err != nil {
		return false, fmt.Errorf("closing invoices card %s: %w", ref, err)
	}
	return tag.RowsAffected() == 1, nil
}

// recordEvent stores a webhook event id. It reports false when the id was
// already handled (a redelivery).
func recordEvent(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, eventID, eventType string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO app_invoices_webhook_events (tenant_id, event_id, event_type)
		VALUES ($1, $2, $3) ON CONFLICT (tenant_id, event_id) DO NOTHING`, tenantID, eventID, eventType)
	if err != nil {
		return false, fmt.Errorf("recording webhook event: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// forgetEvent removes an event id after its handler failed, so the core's
// retry is processed rather than acknowledged as a duplicate.
func forgetEvent(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, eventID string) {
	_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM app_invoices_webhook_events WHERE tenant_id = $1 AND event_id = $2`,
		tenantID, eventID)
}
