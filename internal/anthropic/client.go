package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://api.anthropic.com"
	messagesPath   = "/v1/messages"
)

// APIError is returned by CreateMessage when the API responds with a
// non-2xx status. Callers use errors.As to branch on StatusCode —
// most notably 429 (rate limit) which usually means the conversation
// has grown past the per-minute input-token budget and should be
// reset rather than retried.
type APIError struct {
	StatusCode int
	Body       string
	// RetryAfter is how long the API asked the caller to wait (its
	// retry-after header), or zero if it didn't say.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("API returned %d: %s", e.StatusCode, e.Body)
}

// IsRateLimit reports whether err is a 429 from the Anthropic API.
func IsRateLimit(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests
}

// Client calls the Claude Messages API.
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewClient creates a new Anthropic API client.
func NewClient(apiKey string) *Client {
	return &Client{
		apiKey:  apiKey,
		baseURL: defaultBaseURL,
		// A full 16k-token agent reply runs past two minutes.
		httpClient: &http.Client{Timeout: 300 * time.Second},
	}
}

// NewClientAt is NewClient against another base URL: a local stand-in for
// the API in tests that script the model's replies.
func NewClientAt(apiKey, baseURL string) *Client {
	c := NewClient(apiKey)
	c.baseURL = strings.TrimRight(baseURL, "/")
	return c
}

// CacheControl marks a content block for prompt caching.
type CacheControl struct {
	Type string `json:"type"`
}

// Message represents a conversation message.
type Message struct {
	Role    string    `json:"role"`
	Content []Content `json:"content"`
}

// Content represents a content block within a message.
//
// The inner Content field is `any` because different block types put
// different shapes there: tool_result uses a string (tool output),
// tool_search_tool_result uses an array (the tool_reference blocks the
// search returned). Using `any` lets responses round-trip through
// session_events JSON storage without losing data.
type Content struct {
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Input any    `json:"input,omitempty"`

	// For tool_result and tool_search_tool_result blocks
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   any    `json:"content,omitempty"`

	// For image blocks. Only ever set on an outgoing user-message vision
	// input (see ImageContent / DescribeImage); never inside a tool_result.
	Source *ImageSource `json:"source,omitempty"`

	// For thinking and redacted_thinking blocks. The 5.x models think before
	// answering without being asked, and the API requires those blocks to
	// come back untouched (text plus signature) with the tool results of the
	// same turn. Dropping the fields here is what turned a thinking block
	// into `{"type":"thinking"}` and a 400 on the next call.
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"` // redacted_thinking payload

	// For prompt caching
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// IsThinking reports whether the block is a thinking or redacted_thinking block.
func (c Content) IsThinking() bool {
	return c.Type == "thinking" || c.Type == "redacted_thinking"
}

// MarshalJSON keeps the "thinking" key on a thinking block even when the
// text is empty. The models sometimes return a signed block with no text,
// and the API rejects it on the way back if the key is missing rather than
// empty, which omitempty would do.
func (c Content) MarshalJSON() ([]byte, error) {
	type plain Content
	if c.Type == "thinking" {
		return json.Marshal(struct {
			plain
			Thinking string `json:"thinking"`
		}{plain(c), c.Thinking})
	}
	return json.Marshal(plain(c))
}

// ImageSource is the source payload of an "image" content block. Only the
// base64 form is used here.
type ImageSource struct {
	Type      string `json:"type"`       // "base64"
	MediaType string `json:"media_type"` // e.g. "image/jpeg"
	Data      string `json:"data"`       // base64-encoded image bytes
}

// ImageContent builds an "image" content block from raw image bytes,
// base64-encoding them. mediaType is the IANA media type (e.g. "image/jpeg").
func ImageContent(mediaType string, raw []byte) Content {
	return Content{
		Type: "image",
		Source: &ImageSource{
			Type:      "base64",
			MediaType: mediaType,
			Data:      base64.StdEncoding.EncodeToString(raw),
		},
	}
}

// SystemBlock is a content block in the system prompt array.
type SystemBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// Tool describes a tool the model can call.
//
// Custom tools leave Type empty and supply Name + Description + InputSchema.
// Server tools (e.g. tool_search_tool_regex_20251119) set Type to the
// server-tool identifier, supply Name, and omit Description/InputSchema.
//
// DeferLoading: if true, the tool's schema is not sent in the request
// prefix; the model must discover it via the tool_search_tool. At least
// one tool in the request must be non-deferred or the API returns 400.
//
// CacheControl: when set on a tool entry, Anthropic caches the prefix up
// to and including that entry. We typically mark the last non-deferred
// tool to cache the always-loaded tool block.
type Tool struct {
	Type         string        `json:"type,omitempty"`
	Name         string        `json:"name"`
	Description  string        `json:"description,omitempty"`
	InputSchema  any           `json:"input_schema,omitempty"`
	DeferLoading bool          `json:"defer_loading,omitempty"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// ToolSearchRegex returns the server-side regex tool-search tool. The
// model invokes this to discover tools that were sent with
// DeferLoading=true; the API expands matching tools inline as
// tool_reference blocks. Supported on Haiku 4.5+, no beta header.
func ToolSearchRegex() Tool {
	return Tool{
		Type: "tool_search_tool_regex_20251119",
		Name: "tool_search_tool_regex",
	}
}

// Request is the Messages API request body.
type Request struct {
	Model        string        `json:"model"`
	MaxTokens    int           `json:"max_tokens"`
	System       []SystemBlock `json:"system,omitempty"`
	Messages     []Message     `json:"messages"`
	Tools        []Tool        `json:"tools,omitempty"`
	CacheControl *CacheControl `json:"cache_control,omitempty"` // automatic caching
}

// Response is the Messages API response body.
type Response struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Role       string    `json:"role"`
	Content    []Content `json:"content"`
	Model      string    `json:"model"`
	StopReason string    `json:"stop_reason"`
	Usage      Usage     `json:"usage"`
}

// Usage contains token usage information.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// ToolUses extracts all tool_use blocks from the response.
func (r *Response) ToolUses() []Content {
	var uses []Content
	for _, c := range r.Content {
		if c.Type == "tool_use" {
			uses = append(uses, c)
		}
	}
	return uses
}

// TextContent extracts the concatenated text from all text blocks.
func (r *Response) TextContent() string {
	var b strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// Ephemeral returns a cache control marker for prompt caching.
func Ephemeral() *CacheControl {
	return &CacheControl{Type: "ephemeral"}
}

// createMessageOnce sends a request to the Claude Messages API, once, on
// the key stamped on ctx (see keys.go) or the global key. CreateMessage
// (retry.go) wraps it with the retry on 429 and 529, so the key is picked
// and its cooldown checked again on every attempt.
func (c *Client) createMessageOnce(ctx context.Context, req *Request) (*Response, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}
	key, err := c.pickKey(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.checkCooldown(key, req.Model); err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+messagesPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", key.secret)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("calling API: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		apiErr := &APIError{StatusCode: resp.StatusCode, Body: string(respBody), RetryAfter: ParseRetryAfter(resp.Header, now())}
		return nil, c.keyFailure(ctx, key, req.Model, resp, apiErr)
	}

	var result Response
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	keyAccepted(ctx, key)

	return &result, nil
}
