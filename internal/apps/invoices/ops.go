package invoices

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/mrdon/kit/internal/services"
)

// schemaFS holds a snapshot of the core's GET /v1/operations for the
// operations Kit exposes: each one's input schema, description and whether
// it writes. Kit hands those schemas to the model unchanged, so the model
// sees exactly what the core validates. Refresh the snapshot when the core
// adds or changes a field (README.md says how).
//
//go:embed schemas/core_ops.json
var schemaFS embed.FS

// coreOp is one operation as the snapshot describes it.
type coreOp struct {
	Write       bool           `json:"write"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

var coreOps = mustLoadCoreOps()

func mustLoadCoreOps() map[string]coreOp {
	raw, err := schemaFS.ReadFile("schemas/core_ops.json")
	if err != nil {
		panic(fmt.Errorf("invoices: reading core schema snapshot: %w", err))
	}
	var ops map[string]coreOp
	if err := json.Unmarshal(raw, &ops); err != nil {
		panic(fmt.Errorf("invoices: parsing core schema snapshot: %w", err))
	}
	return ops
}

// toolSpec maps one Kit tool onto one core operation.
type toolSpec struct {
	Tool string // Kit tool name
	Op   string // core operation name
	Lead string // Kit's one-line framing; the core's description follows
}

// toolSpecs is every invoices tool, in the order the agent sees them.
var toolSpecs = []toolSpec{
	{"invoices_whoami", "whoami", "Who Kit is acting as in the invoicing core and what that chain may do. Call it after a refusal to see which link refused."},
	{"invoices_setup_status", "get_setup_status", "What still has to be set up in the invoicing core before invoices can go out."},
	{"invoices_search_customers", "search_customers", "Find customers in the invoicing core."},
	{"invoices_get_customer", "get_customer", "One customer with balances computed by the core."},
	{"invoices_upsert_customer", "upsert_customer", "Create or update a customer."},
	{"invoices_list_products", "list_products", "The product list with list prices."},
	{"invoices_get_effective_prices", "get_effective_prices", "What a particular customer pays for products."},
	{"invoices_quote", "quote_invoice", "Dry-run an invoice: the core prices it and says whether issuing would be allowed, need approval, or be refused."},
	{"invoices_create_draft", "create_draft_invoice", "Create a draft invoice. Pass the lines as the person said them (product/sku and qty); the core prices them."},
	{"invoices_update_draft", "update_draft_invoice", "Edit a draft invoice."},
	{"invoices_issue", "issue_invoice", "Issue a draft invoice (number it, email it). May come back pending approval: then tell the person who must approve and give the link."},
	{"invoices_get_invoice", "get_invoice", "One invoice with lines, totals, payments and balance as the core computed them."},
	{"invoices_list_invoices", "list_invoices", "List invoices with filters."},
	{"invoices_mark_delivered", "mark_delivered", "Record that an issued invoice was delivered."},
	{"invoices_batch_pdf", "render_batch_pdf", "Print several invoices as one PDF for a delivery run. Returns a download link."},
	{"invoices_record_payment", "record_payment", "Record a check, outside ACH, cash or other payment received."},
	{"invoices_apply_payment", "apply_payment", "Apply a payment's unapplied money (customer credit) to invoices."},
	{"invoices_customer_credit", "get_customer_credit", "A customer's unapplied credit."},
	{"invoices_ar_summary", "ar_summary", "Who owes what: aging computed by the core."},
	{"invoices_attention", "list_attention", "What needs attention in invoicing right now (facts from the core; you judge what matters)."},
	{"invoices_request_customer_document", "request_customer_document", "Ask a customer to upload a document (usually a tax exemption certificate) through a link the core sends."},
	{"invoices_list_approvals", "list_approvals", "Approval requests you asked for or must decide."},
	{"invoices_get_approval", "get_approval", "One approval request and its status."},
	{"invoices_wait_for_approval", "wait_for_approval", "Wait up to 25 seconds for an approval to be decided."},
}

// writeGuidance is appended to every write tool's description.
const writeGuidance = "\n\nThe invoicing core decides who may do this and computes every total; never send totals or " +
	"amounts the person didn't say. On a pending approval, tell the person who must approve and give the link. " +
	"On a refusal, explain the remedy and stop: never retry around it. Optional request_ref: a short label " +
	"you set only when the person really wants a second, identical request in this conversation."

const readGuidance = "\n\nRead-only. Numbers in the result are computed by the core (money in cents); report them, " +
	"don't recompute them."

// specFor finds the spec for a Kit tool name.
func specFor(tool string) (toolSpec, bool) {
	for _, s := range toolSpecs {
		if s.Tool == tool {
			return s, true
		}
	}
	return toolSpec{}, false
}

// isWrite reports whether the op writes, per the core's snapshot.
func (s toolSpec) isWrite() bool { return coreOps[s.Op].Write }

// invoicesToolMetas builds the shared metadata for both surfaces from the
// spec table and the core's schemas.
func invoicesToolMetas() []services.ToolMeta {
	out := make([]services.ToolMeta, 0, len(toolSpecs))
	for _, s := range toolSpecs {
		op, ok := coreOps[s.Op]
		if !ok {
			panic(fmt.Sprintf("invoices: %s maps to %s, which is not in the core schema snapshot", s.Tool, s.Op))
		}
		schema := maps.Clone(op.InputSchema)
		desc := s.Lead + "\n\n" + op.Description
		if op.Write {
			props := maps.Clone(asMap(schema["properties"]))
			props["request_ref"] = services.Field("string",
				"Optional. Set only when the person deliberately repeats an identical request in this conversation.")
			schema["properties"] = props
			desc += writeGuidance
		} else {
			desc += readGuidance
		}
		out = append(out, services.ToolMeta{Name: s.Tool, Description: desc, Schema: schema})
	}
	return append(out, localToolMetas()...)
}

// localToolMetas are Kit's own tools for a person's invoicing connection.
func localToolMetas() []services.ToolMeta {
	empty := map[string]any{"type": "object", "properties": map[string]any{}}
	return []services.ToolMeta{
		{Name: toolConnect, Schema: empty, Description: "Whether the person has connected their own invoicing " +
			"account, and the link to connect (or reconnect). Connecting once lets Kit act as them in the invoicing " +
			"core, within what they allow on the core's own page. Use it when they ask to connect, when a tool says " +
			"they aren't connected, or to change what Kit may do for them."},
		{Name: toolDisconnect, Schema: empty, Description: "Disconnect the person's invoicing account: the core " +
			"revokes Kit's access for them and Kit forgets it. Only when the person asks."},
	}
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
