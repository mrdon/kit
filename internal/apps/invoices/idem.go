package invoices

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// IdempotencyKey derives the key for a write from what identifies the
// request on Kit's side: the tenant, the conversation it came from (scope),
// the operation, its canonical input, and an optional request_ref the model
// passes when the person really means a second, identical request.
//
// It is deterministic on purpose. Kit's agent loop can repeat a tool call
// (a retried Slack event, a model that calls the same tool twice in one
// thread); with the same key the core replays its stored answer instead of
// issuing a second invoice or recording a check twice.
func IdempotencyKey(tenantID uuid.UUID, scope, op string, input json.RawMessage, ref string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", tenantID, scope, op)
	h.Write(canonicalJSON(input))
	fmt.Fprintf(h, "\x00%s", ref)
	return "kit-" + op + "-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// SessionScope is the idempotency scope for an agent run: one Slack thread
// (or job run) is one Kit session.
func SessionScope(sessionID uuid.UUID) string { return "session:" + sessionID.String() }

// mcpBucket is how long identical MCP writes from one user count as the
// same request. MCP has no conversation id Kit can see.
const mcpBucket = 10 * time.Minute

// MCPScope is the idempotency scope for an MCP call: the user and a
// ten-minute bucket, like the core's own derived keys.
func MCPScope(userID uuid.UUID, now time.Time) string {
	return fmt.Sprintf("mcp:%s:%d", userID, now.Unix()/int64(mcpBucket.Seconds()))
}

// canonicalJSON re-encodes v with sorted keys and no insignificant space, so
// key order or spacing in the model's arguments never changes the key.
// Input that isn't JSON is hashed as is.
func canonicalJSON(raw json.RawMessage) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}
