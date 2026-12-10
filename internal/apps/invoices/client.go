package invoices

import (
	"bytes"
	"context"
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
// core). Kit authenticates with one integration API key and asserts which
// Slack user it acts for; the core decides what that user may do.
const (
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
type Identity struct {
	SlackUserID string
	AgentLabel  string
	AgentKind   string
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
	if id.SlackUserID == "" {
		return nil, fmt.Errorf("calling %s: no Slack user to act for", op)
	}
	body, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encoding %s input: %w", op, err)
	}
	if string(body) == "null" {
		body = []byte("{}")
	}
	var lastErr error
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		res, wait, err := c.attempt(ctx, id, op, body, opts)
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
func (c *Client) attempt(ctx context.Context, id Identity, op string, body []byte, opts CallOptions) (*Result, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/ops/"+op, bytes.NewReader(body))
	if err != nil {
		return nil, -1, fmt.Errorf("building %s request: %w", op, err)
	}
	c.setHeaders(req, id, opts)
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

func (c *Client) setHeaders(req *http.Request, id Identity, opts CallOptions) {
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kit-invoices/1")
	req.Header.Set(headerActingProvider, "slack")
	req.Header.Set(headerActingUser, id.SlackUserID)
	if id.AgentLabel != "" {
		req.Header.Set(headerAgent, id.AgentLabel)
	}
	if id.AgentKind != "" {
		req.Header.Set(headerAgentKind, id.AgentKind)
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

// maxRetryWait is the longest Retry-After Kit will sit through inside one
// tool call. Longer than that, the refusal goes back to the model.
const maxRetryWait = 5 * time.Second

// retryDelay decides whether a core error is worth repeating. Only
// transient conditions qualify: the gateway or the core being briefly
// unavailable, a rate limit with a short Retry-After, the same idempotency
// key still in flight, or an internal error the core itself marks retry.
// Every policy or permission refusal stops here.
func retryDelay(e *Error) time.Duration {
	switch {
	case e.Status == http.StatusBadGateway || e.Status == http.StatusServiceUnavailable ||
		e.Status == http.StatusGatewayTimeout:
		return backoff(e.RetryAfter)
	case e.Code == "rate_limited" || (e.Code == "conflict" && e.Remedy == "retry") ||
		(e.Code == "internal" && e.Remedy == "retry"):
		if d := time.Duration(e.RetryAfter) * time.Second; d > maxRetryWait {
			return -1
		}
		return backoff(e.RetryAfter)
	}
	return -1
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
