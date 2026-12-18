package invoices

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Error is the core's error envelope ({"error": {...}}), decoded. Kit
// relays it rather than interpreting it: the code, remedy and links are the
// core's answer to "what now?".
type Error struct {
	Status      int
	Code        string
	Message     string
	Remedy      string
	DeniedBy    string
	Rule        string
	ApprovalID  string
	ApprovalURL string
	HandoffURL  string
	RetryAfter  int
	RequestID   string
	// Details are the envelope's other fields (approver_role,
	// approver_principal_id, expires_at, on_approve, because, limit, ...).
	Details map[string]any
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "invoicing core: " + e.Code
	}
	return "invoicing core: " + e.Code + ": " + e.Message
}

// Pending reports whether the operation is waiting for an approval rather
// than refused.
func (e *Error) Pending() bool { return e.Code == "pending_approval" }

// Detail returns a string detail field, or "".
func (e *Error) Detail(key string) string {
	if v, ok := e.Details[key].(string); ok {
		return v
	}
	return ""
}

// decodeError turns a non-200 response into an *Error. A body that isn't
// the envelope (a proxy's HTML error page) still yields an Error carrying
// the status, so callers branch on one type.
func decodeError(status int, h http.Header, raw []byte) *Error {
	e := &Error{Status: status, RetryAfter: parseRetryAfter(h)}
	var env struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Error == nil {
		e.Code = "unexpected_response"
		e.Message = fmt.Sprintf("The invoicing core answered HTTP %d without an error envelope.", status)
		if status >= 500 {
			e.Remedy = "retry"
		}
		return e
	}
	take := func(k string) string {
		v, _ := env.Error[k].(string)
		delete(env.Error, k)
		return v
	}
	e.Code, e.Message, e.Remedy = take("code"), take("message"), take("remedy")
	e.DeniedBy, e.Rule = take("denied_by"), take("rule")
	e.ApprovalID, e.ApprovalURL, e.HandoffURL = take("approval_id"), take("approval_url"), take("handoff_url")
	e.RequestID = take("request_id")
	if n, ok := env.Error["retry_after"].(float64); ok {
		e.RetryAfter = int(n)
	}
	delete(env.Error, "retry_after")
	e.Details = env.Error
	return e
}

// remedyHints say in plain words what each stable remedy asks for. The
// remedy code itself comes from the core; this is presentation only.
var remedyHints = map[string]string{
	"ask_owner":                 "only the business owner can change this (a role or the Kit integration's ceiling in the invoicing core)",
	"ask_user":                  "the person needs to renew or widen their own access",
	"request_approval":          "it needs an approval; issuing again will ask the right approver",
	"wait_for_approval":         "an approval is already pending; wait for it",
	"handoff_to_human":          "a person has to sort this out (see the link, if any)",
	"fix_request":               "change the request and try again",
	"refetch_and_retry":         "re-read the record and try again",
	"use_new_idempotency_key":   "the same request reference was used for something different; pass a new request_ref",
	"retry_later":               "try again a little later",
	"retry":                     "a temporary problem; trying again may work",
	"collect_payment":           "collect payment on the past-due invoices first",
	"use_room_fee_or_gratuity":  "relabel the line as room_fee or gratuity",
	"request_customer_document": "ask the customer for the document (invoices_request_customer_document)",
	"reverse_payments_first":    "the payments on it have to be reversed first",
	"reauthenticate":            "Kit's credential for the invoicing core is not accepted; an admin must reconnect it",
}

// FormatError renders a refusal for the model to relay. It keeps the
// core's own message and remedy, adds the plain-words hint, and repeats the
// rule the model must follow: no working around a refusal.
func FormatError(op string, e *Error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The invoicing core refused %s: %s\n", op, firstNonEmpty(e.Message, e.Code))
	fmt.Fprintf(&b, "code: %s\n", e.Code)
	if e.Remedy != "" {
		fmt.Fprintf(&b, "remedy: %s", e.Remedy)
		if h := remedyHints[e.Remedy]; h != "" {
			fmt.Fprintf(&b, " (%s)", h)
		}
		b.WriteString("\n")
	}
	writeIf(&b, "refused by", e.DeniedBy)
	writeIf(&b, "rule", e.Rule)
	writeIf(&b, "link for a person", e.HandoffURL)
	writeIf(&b, "approval page", e.ApprovalURL)
	writeDetails(&b, e.Details)
	writeIf(&b, "request_id", e.RequestID)
	b.WriteString("Tell the person what was refused and what the remedy says. Do not retry the same call, " +
		"change the amounts, or try another tool to get around this refusal.")
	return b.String()
}

func writeDetails(b *strings.Builder, d map[string]any) {
	if len(d) == 0 {
		return
	}
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, err := json.Marshal(d[k])
		if err != nil {
			continue
		}
		fmt.Fprintf(b, "%s: %s\n", k, v)
	}
}

func writeIf(b *strings.Builder, label, v string) {
	if v != "" {
		fmt.Fprintf(b, "%s: %s\n", label, v)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
