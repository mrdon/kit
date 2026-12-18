package invoices

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mrdon/kit/internal/apps/attachment"
	store "github.com/mrdon/kit/internal/attachment"
	"github.com/mrdon/kit/internal/models"
)

// batchPDF is render_batch_pdf's output.
type batchPDF struct {
	Filename    string   `json:"filename"`
	ContentType string   `json:"content_type"`
	PDFBase64   string   `json:"pdf_base64"`
	InvoiceIDs  []string `json:"invoice_ids"`
}

// storeBatchPDF keeps the core's batch PDF in Kit's attachment store
// (encrypted, tenant-scoped) and hands the model a signed download link.
// The PDF itself never goes into the model's context.
func (a *App) storeBatchPDF(ctx context.Context, inv invocation, res *Result) outcome {
	var pdf batchPDF
	if err := json.Unmarshal(res.Data, &pdf); err != nil {
		return outcome{Text: "The invoicing core's PDF answer couldn't be read: " + err.Error(), Failed: true}
	}
	if len(pdf.InvoiceIDs) == 0 || pdf.PDFBase64 == "" {
		return outcome{Text: "No invoices matched, so there is nothing to print."}
	}
	link, err := a.savePDF(ctx, inv, pdf)
	if err != nil {
		slog.Warn("invoices: storing batch PDF", "tenant_id", inv.TenantID, "error", err)
		return outcome{Text: "The core rendered the PDF but Kit couldn't store it: " + err.Error(), Failed: true}
	}
	return outcome{Text: fmt.Sprintf("Batch PDF of %d invoice(s) is ready: %s\nThe link works for about 6 hours. "+
		"Give the person the link; invoice ids: %s", len(pdf.InvoiceIDs), link, strings.Join(pdf.InvoiceIDs, ", "))}
}

func (a *App) savePDF(ctx context.Context, inv invocation, pdf batchPDF) (string, error) {
	if a.enc == nil || a.pool == nil {
		return "", ErrNotReady
	}
	raw, err := base64.StdEncoding.DecodeString(pdf.PDFBase64)
	if err != nil {
		return "", fmt.Errorf("decoding PDF: %w", err)
	}
	name := firstNonEmpty(pdf.Filename, "invoices.pdf")
	mime := firstNonEmpty(pdf.ContentType, "application/pdf")
	att, err := store.NewService(a.pool, a.enc).Store(ctx, inv.TenantID, inv.UserID, name, mime, raw)
	if err != nil {
		return "", fmt.Errorf("storing PDF: %w", err)
	}
	tenant, err := models.GetTenantByID(ctx, a.pool, inv.TenantID)
	if err != nil || tenant == nil {
		return "", errors.New("tenant not found")
	}
	inst := attachment.Instance()
	if inst == nil {
		return "", errors.New("attachment links aren't configured on this server")
	}
	rel := inst.SignedURL(tenant.Slug, inv.UserID, inv.TenantID, att.ID)
	if rel == "" {
		return "", errors.New("attachment links aren't configured on this server")
	}
	return strings.TrimRight(a.baseURL, "/") + rel, nil
}
