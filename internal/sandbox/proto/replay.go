package proto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Surviving a dropped connection (docs/agent-sandbox.md, section 2).
//
// A request that changes the sandbox (exec, write) or is costly to
// repeat (changed_files) is run at most once per request id. The runner
// keeps each one's result in an outbox, keyed by the session and the
// JSON-RPC id Kit chose, until Kit acknowledges it. A request is also
// bound to a hash of its method and exact parameter bytes, which each
// side computes for itself: an id that comes back with different bytes
// is refused, never run and never answered with another request's
// result.

// Methods Kit calls on the runner for replay.
const (
	// MethodReplay asks for the outcome of a request Kit sent before the
	// connection dropped.
	MethodReplay = "results.replay"
	// MethodAck is a notification: Kit has the results of these
	// requests, and the runner may forget them.
	MethodAck = "results.ack"
)

// CodeReplayMismatch is returned for a request id the runner has seen
// with different parameters.
const CodeReplayMismatch = -32007

// GraceSeconds is how long each side holds a session for the other
// after the connection between them drops. Shared so they cannot drift.
const GraceSeconds = 300

// Outbox bounds, per session.
const (
	// MaxOutboxResults is how many finished, unacknowledged results a
	// runner keeps; MaxOutboxBytes caps their total size.
	MaxOutboxResults = 16
	MaxOutboxBytes   = 32 << 20
)

// ReqHash binds a request id to what was asked: hex SHA-256 over the
// method and the params in a canonical form (object keys sorted, no
// insignificant space), because the JSON-RPC library does not hand a
// request's params to the receiver byte for byte as they were sent. Two
// requests hash the same only if they ask the same thing.
func ReqHash(method string, params []byte) string {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write(canonical(params))
	return hex.EncodeToString(h.Sum(nil))
}

// canonical re-encodes JSON deterministically. Numbers keep their
// digits. Input that is not JSON is hashed as it is.
func canonical(raw []byte) []byte {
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

// ReplayParams names one earlier request.
type ReplayParams struct {
	SessionID string `json:"session_id"`
	ID        string `json:"id"`
	Hash      string `json:"hash"`
}

// States of a replayed request.
const (
	// ReplayDone: the request ran; Result or Error is its outcome.
	ReplayDone = "done"
	// ReplayUnknown: the runner never received the request. Kit may send
	// it again under the same id.
	ReplayUnknown = "unknown"
	// ReplayGone: the request ran, but its result is no longer held (it
	// was acknowledged, or pushed out of a full outbox). It must not be
	// sent again.
	ReplayGone = "gone"
)

// ReplayResult is the runner's answer. ID and Hash echo the request the
// outcome belongs to; Kit refuses an answer whose echo is not what it
// asked for. A request still running is answered when it finishes.
type ReplayResult struct {
	ID     string          `json:"id"`
	Hash   string          `json:"hash"`
	State  string          `json:"state"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ReplayError    `json:"error,omitempty"`
}

// ReplayError is the JSON-RPC error a replayed request ended with.
type ReplayError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

// AckParams lists requests whose results Kit holds.
type AckParams struct {
	SessionID string   `json:"session_id"`
	IDs       []string `json:"ids"`
}
