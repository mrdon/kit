package invoices

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Request headers of the core's REST contract (internal/api/auth.go in the
// core). Kit calls either with a person's own OAuth access token (they
// connected once; preferred), or with its integration API key asserting
// which Slack user it acts for (the fallback). The core decides what that
// user may do.
const (
	headerRequestID      = "X-Request-Id"
	headerActingProvider = "Invoices-Acting-User-Provider"
	headerActingUser     = "Invoices-Acting-User"
	headerAgent          = "Invoices-Agent"
	headerAgentKind      = "Invoices-Agent-Kind"
	headerIdempotencyKey = "Idempotency-Key"
	headerApprovalToken  = "Invoices-Approval-Token"
	headerOnApprove      = "Invoices-On-Approve"
)

// Agent labels Kit uses inside its integration. The kind only matters the
// first time the core sees a label.
const (
	AgentSlackChat = "kit/slack-chat"
	AgentMCP       = "kit/mcp"
	AgentScheduler = "kit/scheduler"
	AgentWebhooks  = "kit/webhooks"

	KindInteractive = "interactive"
	KindHeadless    = "headless"
)

// maxResponseBytes bounds a response body. A batch PDF comes back as
// base64 inside JSON, so this is sized for a delivery run, not a lookup.
const maxResponseBytes = 32 << 20

// defaultTimeout bounds one attempt. wait_for_approval holds the request
// for up to 25 seconds on the core's side, so this has to be longer.
const defaultTimeout = 45 * time.Second

// Identity is who a call acts for: the Slack user, and which of Kit's
// agents is calling. The core maps the Slack id to one of its users.
//
// With Tokens set, the call carries the person's own OAuth access token
// and no acting-user or agent headers (the core refuses those with an
// OAuth token: it already knows the user and the agent they consented
// to). AgentLabel then only names Kit's surface in the request id, which
// the core writes to its audit log.
type Identity struct {
	SlackUserID string
	AgentLabel  string
	AgentKind   string
	Tokens      tokenSource
}

func (id Identity) oauth() bool { return id.Tokens != nil }

// maxSurfaceLen keeps "kit.<surface>.<16 hex>" within the core's 128.
const maxSurfaceLen = 64

// requestID names Kit's surface in the request id the core records with
// every audit event ("kit.slack-chat.<random>"), so one OAuth connection
// used from Slack, MCP and jobs can still be told apart. The core keeps an
// id only if it matches ^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$, so the
// surface is reduced to [a-z0-9-] and capped.
func requestID(label string) string {
	surface := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimPrefix(label, "kit/")))
	if len(surface) > maxSurfaceLen {
		surface = surface[:maxSurfaceLen]
	}
	if surface == "" {
		surface = "kit"
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "kit." + surface + "." + hex.EncodeToString(b)
}

// CallOptions are the per-call headers beyond identity.
type CallOptions struct {
	// IdempotencyKey is required for writes. Retries reuse it, so a retry
	// can never run a write twice.
	IdempotencyKey string
	ApprovalToken  string
	OnApprove      string
}

// Result is a successful response.
type Result struct {
	Data      json.RawMessage
	RequestID string
	Replayed  bool
}

// Client talks to one tenant's invoicing core. It holds the integration
// API key; nothing it returns or logs contains the key.
type Client struct {
	baseURL     string
	apiKey      string
	http        *http.Client
	maxAttempts int
	sleep       func(ctx context.Context, d time.Duration) error
}

// NewClient builds a client for baseURL (with or without a trailing /v1).
func NewClient(baseURL, apiKey string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	base = strings.TrimSuffix(base, "/v1")
	return &Client{baseURL: base, apiKey: apiKey, http: hc, maxAttempts: 3, sleep: sleepCtx}
}

// Call runs one core operation through POST /v1/ops/{op}, which accepts the
// whole input as a JSON body for every operation. Writes must carry an
// idempotency key. Retries happen only where a repeat is harmless: a read,
// or a write resent with the same key (the core replays the stored answer).
// A refusal from the core comes back as *Error and is never retried.
func (c *Client) Call(ctx context.Context, id Identity, op string, write bool, input any, opts CallOptions) (*Result, error) {
	if write && opts.IdempotencyKey == "" {
		return nil, fmt.Errorf("calling %s: a write needs an idempotency key", op)
	}
	if !id.oauth() && id.SlackUserID == "" {
		return nil, fmt.Errorf("calling %s: no Slack user to act for", op)
	}
	bearer := c.apiKey
	if id.oauth() {
		var err error
		if bearer, err = id.Tokens.AccessToken(ctx, ""); err != nil {
			return nil, fmt.Errorf("calling %s: %w", op, err)
		}
	}
	rid := requestID(id.AgentLabel)
	body, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encoding %s input: %w", op, err)
	}
	if string(body) == "null" {
		body = []byte("{}")
	}
	var lastErr error
	renewed := false
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		res, wait, err := c.attempt(ctx, id, bearer, rid, op, body, opts)
		if err != nil && id.oauth() && !renewed && tokenRejected(err) {
			// The access token died early (revoked, or the clock is off):
			// get a fresh one once and try again straight away.
			renewed = true
			if bearer, err = id.Tokens.AccessToken(ctx, bearer); err != nil {
				return nil, fmt.Errorf("calling %s: %w", op, err)
			}
			res, wait, err = c.attempt(ctx, id, bearer, rid, op, body, opts)
		}
		if err == nil {
			return res, nil
		}
		lastErr = err
		if wait < 0 || attempt == c.maxAttempts {
			break
		}
		if serr := c.sleep(ctx, wait); serr != nil {
			return nil, fmt.Errorf("calling %s: %w", op, serr)
		}
	}
	return nil, lastErr
}

// attempt makes one request. wait >= 0 means the failure is safe to retry
// after that delay; wait < 0 means stop.
func (c *Client) attempt(ctx context.Context, id Identity, bearer, rid, op string, body []byte, opts CallOptions,
) (*Result, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ops/"+op, bytes.NewReader(body))
	if err != nil {
		return nil, -1, fmt.Errorf("building %s request: %w", op, err)
	}
	c.setHeaders(req, id, bearer, rid, opts)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, -1, fmt.Errorf("calling %s: %w", op, ctx.Err())
		}
		return nil, backoff(0), fmt.Errorf("calling the invoicing core (%s): %w", op, redactTransport(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, backoff(0), fmt.Errorf("reading %s response: %w", op, err)
	}
	if resp.StatusCode == http.StatusOK {
		res, err := decodeSuccess(raw)
		if err != nil {
			return nil, -1, fmt.Errorf("decoding %s response: %w", op, err)
		}
		return res, 0, nil
	}
	apiErr := decodeError(resp.StatusCode, resp.Header, raw)
	return nil, retryDelay(apiErr), apiErr
}

func (c *Client) setHeaders(req *http.Request, id Identity, bearer, rid string, opts CallOptions) {
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kit-invoices/1")
	req.Header.Set(headerRequestID, rid)
	if !id.oauth() {
		req.Header.Set(headerActingProvider, "slack")
		req.Header.Set(headerActingUser, id.SlackUserID)
		if id.AgentLabel != "" {
			req.Header.Set(headerAgent, id.AgentLabel)
		}
		if id.AgentKind != "" {
			req.Header.Set(headerAgentKind, id.AgentKind)
		}
	}
	if opts.IdempotencyKey != "" {
		req.Header.Set(headerIdempotencyKey, opts.IdempotencyKey)
	}
	if opts.ApprovalToken != "" {
		req.Header.Set(headerApprovalToken, opts.ApprovalToken)
	}
	if opts.OnApprove != "" {
		req.Header.Set(headerOnApprove, opts.OnApprove)
	}
}

func decodeSuccess(raw []byte) (*Result, error) {
	var env struct {
		Data json.RawMessage `json:"data"`
		Meta struct {
			RequestID string `json:"request_id"`
			Replayed  bool   `json:"replayed"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return &Result{Data: env.Data, RequestID: env.Meta.RequestID, Replayed: env.Meta.Replayed}, nil
}

// tokenRejected reports whether the core refused the credential itself
// (an expired or revoked access token), as opposed to the request.
func tokenRejected(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusUnauthorized
}

// maxRetryWait is the longest Retry-After Kit will sit through inside one
// tool call. Longer than that, the refusal goes back to the model.
const maxRetryWait = 5 * time.Second

// retryDelay decides whether a core error is worth repeating. Only
// transient conditions qualify: the gateway or the core being briefly
// unavailable, a rate limit with a short Retry-After, the same idempotency
// key still in flight, or an internal error the core itself marks retry.
// Every policy or permission refusal stops here.
func retryDelay(e *Error) time.Duration {
	transient := e.Status == http.StatusBadGateway || e.Status == http.StatusServiceUnavailable ||
		e.Status == http.StatusGatewayTimeout ||
		e.Code == "rate_limited" || (e.Code == "conflict" && e.Remedy == "retry") ||
		(e.Code == "internal" && e.Remedy == "retry")
	if !transient || time.Duration(e.RetryAfter)*time.Second > maxRetryWait {
		return -1
	}
	return backoff(e.RetryAfter)
}

func backoff(retryAfter int) time.Duration {
	if retryAfter > 0 {
		return time.Duration(retryAfter) * time.Second
	}
	return 300 * time.Millisecond
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// redactTransport keeps a transport error's kind without echoing a URL
// that might carry anything sensitive.
func redactTransport(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("timed out")
	}
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) && ue.Unwrap() != nil {
		return ue.Unwrap()
	}
	return err
}

// parseRetryAfter reads a Retry-After header in seconds.
func parseRetryAfter(h http.Header) int {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
