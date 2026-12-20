package slack

// Personas and reactions: how one Kit bot speaks as several named agents
// (docs/agent-swarm.md, section 4). A persona is a display name and icon
// sent with chat.postMessage, which needs the chat:write.customize scope.

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"sync/atomic"
)

// APIError is a Slack Web API call that came back ok=false. Code is
// Slack's error string, e.g. "missing_scope" or "channel_not_found".
type APIError struct {
	Method string
	Code   string
}

func (e *APIError) Error() string { return "slack api " + e.Method + ": " + e.Code }

// IsAPIError reports whether err is a Slack API error with this code.
func IsAPIError(err error, code string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// CapturedReaction records a reaction a dry-run client was asked to add
// or remove.
type CapturedReaction struct {
	Channel   string `json:"channel"`
	Timestamp string `json:"timestamp"`
	Name      string `json:"name"`
	Removed   bool   `json:"removed,omitempty"`
}

// persona is the name and icon a client's posts carry.
type persona struct {
	username  string
	iconEmoji string
	// unavailable is set once Slack refuses the persona for want of the
	// scope, so later posts from this client don't pay for a failed call
	// each time.
	unavailable atomic.Bool
}

// shortcode matches a Slack emoji shortcode, the only thing icon_emoji takes.
var shortcode = regexp.MustCompile(`^:[a-z0-9_+'-]+:$`)

// WithPersona returns a client whose posts appear under username, with
// iconEmoji as the avatar. It shares the receiver's token and, in dry-run
// mode, its capture log.
//
// iconEmoji is sent as the avatar when it is a Slack shortcode (":memo:").
// Anything else (a literal emoji character) can't be an avatar, so it is
// put after the name instead. An empty username returns the receiver.
//
// If the workspace installed Kit before it asked for chat:write.customize,
// Slack answers missing_scope; the post is then sent again without the
// persona, as plain Kit, rather than lost.
func (c *Client) WithPersona(username, iconEmoji string) *Client {
	if username == "" {
		return c
	}
	p := &persona{username: username}
	switch {
	case shortcode.MatchString(iconEmoji):
		p.iconEmoji = iconEmoji
	case iconEmoji != "":
		p.username = username + " " + iconEmoji
	}
	root := c
	if c.root != nil {
		root = c.root
	}
	return &Client{
		token: c.token, apiBase: c.apiBase, httpClient: c.httpClient,
		dryRun: c.dryRun, persona: p, root: root,
	}
}

// postAsPersona calls chat.postMessage with the client's persona, if it
// has one, and falls back to a plain post when the scope is missing.
func (c *Client) postAsPersona(ctx context.Context, payload map[string]string) (map[string]any, error) {
	p := c.persona
	if p == nil || p.unavailable.Load() {
		return c.apiCall(ctx, "chat.postMessage", payload)
	}
	withPersona := make(map[string]string, len(payload)+2)
	maps.Copy(withPersona, payload)
	withPersona["username"] = p.username
	if p.iconEmoji != "" {
		withPersona["icon_emoji"] = p.iconEmoji
	}
	resp, err := c.apiCall(ctx, "chat.postMessage", withPersona)
	if !IsAPIError(err, "missing_scope") {
		return resp, err
	}
	p.unavailable.Store(true)
	return c.apiCall(ctx, "chat.postMessage", payload)
}

// react adds or removes a reaction. benign is the Slack error that means
// the message is already in the state asked for.
func (c *Client) react(ctx context.Context, method, benign, channel, timestamp, emoji string) error {
	if c.dryRun {
		sink := c.sink()
		sink.mu.Lock()
		defer sink.mu.Unlock()
		sink.Reactions = append(sink.Reactions, CapturedReaction{
			Channel: channel, Timestamp: timestamp, Name: emoji, Removed: method == "reactions.remove",
		})
		return nil
	}
	_, err := c.apiCall(ctx, method, map[string]string{
		"channel":   channel,
		"timestamp": timestamp,
		"name":      emoji,
	})
	if IsAPIError(err, benign) {
		return nil
	}
	return err
}

// sink is the client whose capture log a dry-run client writes to: the
// client a persona copy was made from, or the client itself.
func (c *Client) sink() *Client {
	if c.root != nil {
		return c.root
	}
	return c
}

// capture records a message a dry-run client would have sent.
func (c *Client) capture(m CapturedMessage) {
	sink := c.sink()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.Captured = append(sink.Captured, m)
}
