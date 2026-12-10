package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testClient(f *fakeCore) *Client {
	c := NewClient(f.srv.URL+"/v1/", "inv_key_test_secret", f.srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

var testIdentity = Identity{SlackUserID: "U_SALES", AgentLabel: AgentSlackChat, AgentKind: KindInteractive}

func TestCallSendsContractHeaders(t *testing.T) {
	f := newFakeCore(t)
	f.on("issue_invoice", http.StatusOK, ok(`{"id":"inv_1","status":"issued"}`))
	res, err := testClient(f).Call(context.Background(), testIdentity, "issue_invoice", true,
		json.RawMessage(`{"invoice_id":"inv_1"}`), CallOptions{IdempotencyKey: "kit-issue_invoice-abc", OnApprove: "execute"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if res.RequestID != "req_1" || !strings.Contains(string(res.Data), `"issued"`) {
		t.Fatalf("result = %+v", res)
	}
	calls := f.callsTo("issue_invoice")
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	h := calls[0].Header
	want := map[string]string{
		"Authorization":                 "Bearer inv_key_test_secret",
		"Invoices-Acting-User-Provider": "slack",
		"Invoices-Acting-User":          "U_SALES",
		"Invoices-Agent":                AgentSlackChat,
		"Invoices-Agent-Kind":           KindInteractive,
		"Idempotency-Key":               "kit-issue_invoice-abc",
		"Invoices-On-Approve":           "execute",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if calls[0].Body["invoice_id"] != "inv_1" {
		t.Errorf("body = %v", calls[0].Body)
	}
}

func TestReadsCarryNoIdempotencyKey(t *testing.T) {
	f := newFakeCore(t)
	f.on("list_attention", http.StatusOK, ok(`{"items":[],"count":0}`))
	if _, err := testClient(f).Call(context.Background(), testIdentity, "list_attention", false, struct{}{}, CallOptions{}); err != nil {
		t.Fatalf("call: %v", err)
	}
	if got := f.callsTo("list_attention")[0].Header.Get("Idempotency-Key"); got != "" {
		t.Fatalf("read sent Idempotency-Key %q", got)
	}
}

func TestWriteWithoutKeyNeverLeaves(t *testing.T) {
	f := newFakeCore(t)
	_, err := testClient(f).Call(context.Background(), testIdentity, "record_payment", true, struct{}{}, CallOptions{})
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("err = %v, calls = %d", err, len(f.calls))
	}
}

func TestTransientFailureRetriesWithSameKey(t *testing.T) {
	f := newFakeCore(t)
	f.on("record_payment", http.StatusServiceUnavailable, `<html>bad gateway</html>`)
	f.on("record_payment", http.StatusConflict,
		`{"error":{"code":"conflict","message":"A request with this idempotency key is still in progress.","remedy":"retry","retry_after":1}}`)
	f.on("record_payment", http.StatusOK, ok(`{"id":"pay_1"}`))
	_, err := testClient(f).Call(context.Background(), testIdentity, "record_payment", true,
		map[string]any{"customer_id": "cus_1"}, CallOptions{IdempotencyKey: "kit-record_payment-k1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	calls := f.callsTo("record_payment")
	if len(calls) != 3 {
		t.Fatalf("attempts = %d, want 3", len(calls))
	}
	for i, c := range calls {
		if c.Header.Get("Idempotency-Key") != "kit-record_payment-k1" {
			t.Fatalf("attempt %d key = %q", i, c.Header.Get("Idempotency-Key"))
		}
	}
}

func TestDenialIsNeverRetriedAndDecodes(t *testing.T) {
	f := newFakeCore(t)
	f.on("issue_invoice", http.StatusForbidden, `{"error":{"code":"credit_hold","message":"Example Taproom has invoices 41 days past due.",`+
		`"remedy":"handoff_to_human","denied_by":"policy","rule":"credit_block@v1","request_id":"req_9","past_due":["inv_old"]}}`)
	_, err := testClient(f).Call(context.Background(), testIdentity, "issue_invoice", true,
		map[string]any{"invoice_id": "inv_1"}, CallOptions{IdempotencyKey: "k"})
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v", err)
	}
	if len(f.callsTo("issue_invoice")) != 1 {
		t.Fatalf("a denial was retried")
	}
	if ce.Code != "credit_hold" || ce.Remedy != "handoff_to_human" || ce.DeniedBy != "policy" ||
		ce.Rule != "credit_block@v1" || ce.RequestID != "req_9" || ce.Details["past_due"] == nil {
		t.Fatalf("decoded = %+v", ce)
	}
	text := FormatError("issue_invoice", ce)
	for _, want := range []string{"credit_hold", "handoff_to_human", "41 days past due", "credit_block@v1", "Do not retry"} {
		if !strings.Contains(text, want) {
			t.Errorf("relay text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(err.Error(), "inv_key_") {
		t.Fatal("error text leaked the API key")
	}
}

func TestPendingApprovalDecodes(t *testing.T) {
	f := newFakeCore(t)
	f.on("issue_invoice", http.StatusAccepted, `{"error":{"code":"pending_approval","message":"This needs approval: over the limit.",`+
		`"remedy":"wait_for_approval","approval_id":"apv_1","approval_url":"https://core.example/approvals/apv_1",`+
		`"approver_role":"owner","on_approve":"execute"}}`)
	_, err := testClient(f).Call(context.Background(), testIdentity, "issue_invoice", true,
		map[string]any{"invoice_id": "inv_1"}, CallOptions{IdempotencyKey: "k"})
	var ce *Error
	if !errors.As(err, &ce) || !ce.Pending() {
		t.Fatalf("err = %v", err)
	}
	if ce.ApprovalURL != "https://core.example/approvals/apv_1" || ce.Detail("approver_role") != "owner" {
		t.Fatalf("decoded = %+v", ce)
	}
}

func TestIdempotencyKeyIsDeterministic(t *testing.T) {
	tenant, other := uuid.New(), uuid.New()
	a := IdempotencyKey(tenant, "session:1", "record_payment", json.RawMessage(`{"a":1,"b":"x"}`), "")
	b := IdempotencyKey(tenant, "session:1", "record_payment", json.RawMessage(`{ "b":"x", "a":1 }`), "")
	if a != b {
		t.Fatalf("key order changed the key: %s vs %s", a, b)
	}
	for name, k := range map[string]string{
		"tenant": IdempotencyKey(other, "session:1", "record_payment", json.RawMessage(`{"a":1,"b":"x"}`), ""),
		"scope":  IdempotencyKey(tenant, "session:2", "record_payment", json.RawMessage(`{"a":1,"b":"x"}`), ""),
		"op":     IdempotencyKey(tenant, "session:1", "apply_payment", json.RawMessage(`{"a":1,"b":"x"}`), ""),
		"input":  IdempotencyKey(tenant, "session:1", "record_payment", json.RawMessage(`{"a":2,"b":"x"}`), ""),
		"ref":    IdempotencyKey(tenant, "session:1", "record_payment", json.RawMessage(`{"a":1,"b":"x"}`), "second check"),
	} {
		if k == a {
			t.Errorf("changing %s did not change the key", name)
		}
	}
	if !strings.HasPrefix(a, "kit-record_payment-") || len(a) > 255 || strings.HasPrefix(a, "derived:") {
		t.Fatalf("key shape = %q", a)
	}
}

func TestToolMetasMatchSnapshot(t *testing.T) {
	all := invoicesToolMetas()
	local := localToolMetas()
	if len(all) != len(toolSpecs)+len(local) {
		t.Fatalf("metas = %d, specs = %d + %d local", len(all), len(toolSpecs), len(local))
	}
	metas := all[:len(toolSpecs)]
	for i, m := range all[len(toolSpecs):] {
		if m.Name != local[i].Name || !isLocalTool(m.Name) {
			t.Fatalf("local tool %d = %s", i, m.Name)
		}
	}
	seen := map[string]bool{}
	for i, m := range metas {
		if seen[m.Name] {
			t.Fatalf("duplicate tool %s", m.Name)
		}
		seen[m.Name] = true
		props := asMap(m.Schema["properties"])
		_, hasRef := props["request_ref"]
		if toolSpecs[i].isWrite() != hasRef {
			t.Errorf("%s: write=%v but request_ref present=%v", m.Name, toolSpecs[i].isWrite(), hasRef)
		}
	}
	if _, ok := asMap(coreOps["mark_delivered"].InputSchema["properties"])["proof_photo_base64"]; ok {
		t.Error("mark_delivered still asks the model for base64 photo bytes")
	}
}

func TestLongRetryAfterGoesBackToTheModel(t *testing.T) {
	for _, e := range []*Error{
		{Status: http.StatusServiceUnavailable, Code: "unexpected_response", RetryAfter: 300},
		{Status: http.StatusTooManyRequests, Code: "rate_limited", RetryAfter: 60},
	} {
		if d := retryDelay(e); d >= 0 {
			t.Errorf("%d %s retry_after=%d: waits %v inside the tool call", e.Status, e.Code, e.RetryAfter, d)
		}
	}
	if d := retryDelay(&Error{Status: http.StatusServiceUnavailable, RetryAfter: 2}); d != 2*time.Second {
		t.Errorf("short Retry-After: %v", d)
	}
}
