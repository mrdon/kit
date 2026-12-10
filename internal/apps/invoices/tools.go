package invoices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// invocation is everything a tool call needs about who and where, gathered
// by the agent or MCP handler. Both surfaces then share runTool, so they
// send the same calls and produce the same text.
type invocation struct {
	TenantID uuid.UUID
	UserID   uuid.UUID
	Identity Identity
	// Scope is the idempotency scope (SessionScope or MCPScope).
	Scope string
	// Channel and ThreadTS are where the request came from in Slack, when
	// it did; a decided approval is reported back there.
	Channel  string
	ThreadTS string
}

// outcome is a tool's result text and whether it is a failure (MCP marks
// those as errors; the agent just reads the text).
type outcome struct {
	Text   string
	Failed bool
}

// maxResultChars caps the JSON handed back to the model.
const maxResultChars = 12000

// runTool executes one invoices tool for inv.
func (a *App) runTool(ctx context.Context, inv invocation, tool string, raw json.RawMessage) outcome {
	if isLocalTool(tool) {
		return a.runLocalTool(ctx, inv, tool)
	}
	spec, ok := specFor(tool)
	if !ok {
		return outcome{Text: "Unknown invoices tool " + tool + ".", Failed: true}
	}
	client, cfg, err := a.clientFor(ctx, inv.TenantID)
	if err != nil {
		return outcome{Text: notConnectedText(err), Failed: true}
	}
	var refusal string
	if inv.Identity, refusal = a.identityFor(ctx, inv, cfg); refusal != "" {
		return outcome{Text: refusal, Failed: true}
	}
	input, ref, err := splitInput(raw)
	if err != nil {
		return outcome{Text: "Error: " + err.Error(), Failed: true}
	}
	var opts CallOptions
	if spec.isWrite() {
		opts.IdempotencyKey = IdempotencyKey(inv.TenantID, inv.Scope, spec.Op, input, ref)
	}
	res, err := client.Call(ctx, inv.Identity, spec.Op, spec.isWrite(), input, opts)
	if err != nil {
		return a.failure(ctx, inv, cfg, client, spec, input, err)
	}
	if spec.Op == "render_batch_pdf" {
		return a.storeBatchPDF(ctx, inv, res)
	}
	return outcome{Text: formatResult(spec, res)}
}

// failure turns a call error into the model's text: a pending approval
// posts the approver's card, a refusal is relayed, anything else is a
// transport problem.
func (a *App) failure(ctx context.Context, inv invocation, cfg *Config, client *Client, spec toolSpec,
	input json.RawMessage, err error,
) outcome {
	if text, ok := a.callFailureText(ctx, inv.TenantID, err); ok {
		return outcome{Text: text, Failed: true}
	}
	var ce *Error
	if !errors.As(err, &ce) {
		slog.Warn("invoices: core call failed", "tenant_id", inv.TenantID, "op", spec.Op, "error", err)
		return outcome{Text: "Couldn't reach the invoicing core (" + err.Error() + "). Nothing was changed by Kit; " +
			"tell the person and try again later.", Failed: true}
	}
	if ce.Pending() {
		return outcome{Text: a.onPending(ctx, inv, cfg, client, spec, input, ce)}
	}
	return outcome{Text: FormatError(spec.Op, ce), Failed: true}
}

func notConnectedText(err error) string {
	switch {
	case errors.Is(err, ErrNotConfigured):
		return "The invoicing core isn't connected for this workspace. An admin connects it from the console's " +
			"Integrations page (Invoicing core)."
	case errors.Is(err, ErrNotReady):
		return "The invoices app isn't configured on this Kit server."
	default:
		return "Couldn't load the invoicing core connection: " + err.Error()
	}
}

// splitInput takes the model's arguments, removes Kit's own request_ref
// (the core would reject an unknown field) and returns the input to send.
func splitInput(raw json.RawMessage) (json.RawMessage, string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("{}"), "", nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", fmt.Errorf("the tool input must be a JSON object: %w", err)
	}
	var ref string
	if r, ok := m["request_ref"]; ok {
		_ = json.Unmarshal(r, &ref)
		delete(m, "request_ref")
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, "", fmt.Errorf("re-encoding tool input: %w", err)
	}
	return out, strings.TrimSpace(ref), nil
}

// formatResult hands the core's data back as compact JSON. Kit does not
// reshape or summarise money: the numbers are the core's.
func formatResult(spec toolSpec, res *Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s result", spec.Op)
	if res.Replayed {
		b.WriteString(" (replayed: this same request already ran; nothing ran again)")
	}
	b.WriteString(". Money is in cents.\n")
	var buf bytes.Buffer
	data := res.Data
	if err := json.Compact(&buf, data); err == nil {
		data = buf.Bytes()
	}
	s := string(data)
	if len(s) > maxResultChars {
		s = s[:maxResultChars] + "\n…(truncated; narrow the query or fetch one record)"
	}
	b.WriteString(s)
	return b.String()
}
