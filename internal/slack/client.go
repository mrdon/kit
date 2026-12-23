package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// CapturedMessage records a message that would have been sent in dry-run mode.
type CapturedMessage struct {
	Channel  string `json:"channel"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Text     string `json:"text"`
	// Username and IconEmoji are the persona the message was posted
	// under, if any (see WithPersona).
	Username  string `json:"username,omitempty"`
	IconEmoji string `json:"icon_emoji,omitempty"`
}

// defaultAPIBase is where the Slack Web API lives.
const defaultAPIBase = "https://slack.com/api"

// Client wraps the Slack Web API for posting messages and managing reactions.
type Client struct {
	token      string
	apiBase    string
	httpClient *http.Client
	dryRun     bool
	Captured   []CapturedMessage
	// Reactions records the reactions a dry-run client was asked to add
	// or remove, in order.
	Reactions []CapturedReaction

	// persona and root are set on the copy WithPersona returns; see
	// persona.go.
	persona *persona
	root    *Client
	// mu guards Captured and Reactions on the root client, which several
	// persona copies may write to at once.
	mu sync.Mutex
}

// NewClient creates a new Slack API client with the given bot token.
func NewClient(botToken string) *Client {
	return &Client{
		token:      botToken,
		apiBase:    defaultAPIBase,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// NewClientAt is NewClient against another base URL: a local stand-in for
// the Slack Web API in tests.
func NewClientAt(botToken, apiBase string) *Client {
	c := NewClient(botToken)
	c.apiBase = strings.TrimRight(apiBase, "/")
	return c
}

// NewDryRunClient creates a client that captures messages and reactions
// instead of sending them. Read-only API calls (GetUserInfo,
// OpenConversation, etc.) still hit Slack.
func NewDryRunClient(botToken string) *Client {
	c := NewClient(botToken)
	c.dryRun = true
	return c
}

// PostEphemeral sends a message to a Slack channel that is visible only
// to the given user. If threadTS is non-empty, the ephemeral attaches
// to that thread so the user sees it in-context with the conversation;
// otherwise it appears at channel level. Used by side-channel paths
// that must not land the message in conversations.history (e.g. the
// vault deep-link tool, which posts a one-shot login URL the LLM must
// never see). Slack docs: https://api.slack.com/methods/chat.postEphemeral
func (c *Client) PostEphemeral(ctx context.Context, channel, userID, threadTS, text string) error {
	if c.dryRun {
		c.capture(CapturedMessage{Channel: channel, ThreadTS: threadTS, Text: text})
		return nil
	}
	payload := map[string]string{
		"channel": channel,
		"user":    userID,
		"text":    text,
	}
	if threadTS != "" {
		payload["thread_ts"] = threadTS
	}
	_, err := c.apiCall(ctx, "chat.postEphemeral", payload)
	return err
}

// PostMessage sends a message to a Slack channel, optionally in a thread.
func (c *Client) PostMessage(ctx context.Context, channel, threadTS, text string) error {
	_, err := c.PostMessageReturningTS(ctx, channel, threadTS, text)
	return err
}

// PostMessageReturningTS sends a message and returns its timestamp (for later update/delete).
func (c *Client) PostMessageReturningTS(ctx context.Context, channel, threadTS, text string) (string, error) {
	if c.dryRun {
		msg := CapturedMessage{Channel: channel, ThreadTS: threadTS, Text: text}
		if c.persona != nil {
			msg.Username, msg.IconEmoji = c.persona.username, c.persona.iconEmoji
		}
		c.capture(msg)
		return "dry-run-ts", nil
	}
	payload := map[string]any{
		"channel":   channel,
		"thread_ts": threadTS,
		"text":      text,
		// Slack fetches a link to preview it, with nobody clicking. A model
		// that read hostile text could put what it knows in the URL, so the
		// preview itself would leak it.
		"unfurl_links": false,
		"unfurl_media": false,
	}
	resp, err := c.postAsPersona(ctx, payload)
	if err != nil {
		return "", err
	}
	ts, _ := resp["ts"].(string)
	return ts, nil
}

// UpdateMessage updates an existing message.
func (c *Client) UpdateMessage(ctx context.Context, channel, messageTS, text string) error {
	if c.dryRun {
		return nil
	}
	payload := map[string]string{
		"channel": channel,
		"ts":      messageTS,
		"text":    text,
	}
	_, err := c.apiCall(ctx, "chat.update", payload)
	return err
}

// DeleteMessage deletes a message.
func (c *Client) DeleteMessage(ctx context.Context, channel, messageTS string) error {
	if c.dryRun {
		return nil
	}
	payload := map[string]string{
		"channel": channel,
		"ts":      messageTS,
	}
	_, err := c.apiCall(ctx, "chat.delete", payload)
	return err
}

// AddReaction adds an emoji reaction to a message. Adding one that is
// already there is not an error.
func (c *Client) AddReaction(ctx context.Context, channel, timestamp, emoji string) error {
	return c.react(ctx, "reactions.add", "already_reacted", channel, timestamp, emoji)
}

// RemoveReaction removes an emoji reaction from a message. Removing one
// that isn't there is not an error.
func (c *Client) RemoveReaction(ctx context.Context, channel, timestamp, emoji string) error {
	return c.react(ctx, "reactions.remove", "no_reaction", channel, timestamp, emoji)
}

// OpenConversation opens a DM channel with a user. Returns the channel ID.
// Uses form-encoded POST because some Slack endpoints don't parse JSON bodies.
func (c *Client) OpenConversation(ctx context.Context, userID string) (string, error) {
	resp, err := c.apiFormCall(ctx, "conversations.open", map[string]string{"users": userID})
	if err != nil {
		return "", err
	}

	channel, ok := resp["channel"].(map[string]any)
	if !ok {
		return "", errors.New("unexpected response format")
	}
	channelID, ok := channel["id"].(string)
	if !ok {
		return "", errors.New("missing channel id")
	}
	return channelID, nil
}

// UserInfo holds profile fields fetched from Slack.
type UserInfo struct {
	SlackUserID string
	DisplayName string
	Timezone    string
	// Guest is true for a single- or multi-channel guest; External for
	// someone from another workspace seen through Slack Connect; Bot for
	// a bot user. None of them is a full member of this workspace.
	Guest    bool
	External bool
	Bot      bool
}

// FullMember reports whether the user is a regular member of the
// workspace: not a guest, not external, not a bot.
func (u *UserInfo) FullMember() bool {
	return u != nil && !u.Guest && !u.External && !u.Bot
}

// GetUserInfo fetches a single user's display name and timezone from Slack.
// Uses form-encoded POST because users.info doesn't parse JSON bodies.
func (c *Client) GetUserInfo(ctx context.Context, userID string) (*UserInfo, error) {
	resp, err := c.apiFormCall(ctx, "users.info", map[string]string{"user": userID})
	if err != nil {
		return nil, err
	}
	user, ok := resp["user"].(map[string]any)
	if !ok {
		return nil, errors.New("unexpected users.info response format")
	}
	return parseUserInfo(user), nil
}

// ListAllUsers fetches all workspace members in bulk via users.list (paginated).
// Much more efficient than per-user GetUserInfo calls for syncing.
func (c *Client) ListAllUsers(ctx context.Context) ([]UserInfo, error) {
	var allUsers []UserInfo
	cursor := ""

	for {
		params := map[string]string{"limit": "200"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := c.apiFormCall(ctx, "users.list", params)
		if err != nil {
			return nil, err
		}

		members, _ := resp["members"].([]any)
		for _, m := range members {
			member, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if isBot, _ := member["is_bot"].(bool); isBot {
				continue
			}
			if deleted, _ := member["deleted"].(bool); deleted {
				continue
			}
			allUsers = append(allUsers, *parseUserInfo(member))
		}

		meta, _ := resp["response_metadata"].(map[string]any)
		cursor, _ = meta["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}

	return allUsers, nil
}

func parseUserInfo(user map[string]any) *UserInfo {
	info := &UserInfo{}
	info.SlackUserID, _ = user["id"].(string)
	info.Timezone, _ = user["tz"].(string)
	restricted, _ := user["is_restricted"].(bool)
	ultra, _ := user["is_ultra_restricted"].(bool)
	info.Guest = restricted || ultra
	info.External, _ = user["is_stranger"].(bool)
	info.Bot, _ = user["is_bot"].(bool)
	if profile, ok := user["profile"].(map[string]any); ok {
		info.DisplayName, _ = profile["display_name"].(string)
		if info.DisplayName == "" {
			info.DisplayName, _ = profile["real_name"].(string)
		}
	}
	return info
}

// GetFileContent downloads a file from Slack using the bot token for auth.
func (c *Client) GetFileContent(ctx context.Context, fileURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading file: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("file download returned %d", resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

// ConversationInfo holds basic channel information.
type ConversationInfo struct {
	Name     string
	IsMember bool
}

// GetConversationInfo fetches channel info. Returns name and whether the bot is a member.
func (c *Client) GetConversationInfo(ctx context.Context, channelID string) (*ConversationInfo, error) {
	resp, err := c.apiCall(ctx, "conversations.info", map[string]string{"channel": channelID})
	if err != nil {
		return nil, err
	}
	ch, ok := resp["channel"].(map[string]any)
	if !ok {
		return nil, errors.New("unexpected conversations.info response format")
	}
	info := &ConversationInfo{}
	info.Name, _ = ch["name"].(string)
	info.IsMember, _ = ch["is_member"].(bool)
	return info, nil
}

// HistoryOpts configures a conversation history request.
type HistoryOpts struct {
	Limit  int
	Cursor string
	Oldest string // Unix timestamp string
}

// Message represents a Slack message from channel history.
type Message struct {
	UserID    string
	BotID     string
	Text      string
	Timestamp string
	ThreadTS  string
}

// HistoryResult holds the result of a conversation history call.
type HistoryResult struct {
	Messages   []Message
	NextCursor string
	HasMore    bool
}

// GetConversationHistory fetches messages from a channel.
func (c *Client) GetConversationHistory(ctx context.Context, channelID string, opts HistoryOpts) (*HistoryResult, error) {
	payload := map[string]any{"channel": channelID}
	if opts.Limit > 0 {
		payload["limit"] = opts.Limit
	} else {
		payload["limit"] = 20
	}
	if opts.Cursor != "" {
		payload["cursor"] = opts.Cursor
	}
	if opts.Oldest != "" {
		payload["oldest"] = opts.Oldest
	}

	resp, err := c.apiCall(ctx, "conversations.history", payload)
	if err != nil {
		return nil, err
	}

	result := &HistoryResult{}
	result.HasMore, _ = resp["has_more"].(bool)
	if meta, ok := resp["response_metadata"].(map[string]any); ok {
		result.NextCursor, _ = meta["next_cursor"].(string)
	}

	msgs, _ := resp["messages"].([]any)
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		result.Messages = append(result.Messages, Message{
			UserID:    strVal(msg, "user"),
			BotID:     strVal(msg, "bot_id"),
			Text:      strVal(msg, "text"),
			Timestamp: strVal(msg, "ts"),
			ThreadTS:  strVal(msg, "thread_ts"),
		})
	}
	return result, nil
}

// GetThreadReplies fetches all messages in a thread in chronological order.
// Use this to bootstrap context when Kit joins a thread that was already in progress.
func (c *Client) GetThreadReplies(ctx context.Context, channelID, threadTS string) ([]Message, error) {
	var all []Message
	cursor := ""
	for {
		payload := map[string]any{
			"channel": channelID,
			"ts":      threadTS,
			"limit":   200,
		}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		resp, err := c.apiCall(ctx, "conversations.replies", payload)
		if err != nil {
			return nil, err
		}
		msgs, _ := resp["messages"].([]any)
		for _, m := range msgs {
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			all = append(all, Message{
				UserID:    strVal(msg, "user"),
				BotID:     strVal(msg, "bot_id"),
				Text:      strVal(msg, "text"),
				Timestamp: strVal(msg, "ts"),
				ThreadTS:  strVal(msg, "thread_ts"),
			})
		}
		meta, _ := resp["response_metadata"].(map[string]any)
		cursor, _ = meta["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	return all, nil
}

// FormatTimestamp converts a Unix timestamp to a readable date-time string.
func FormatTimestamp(unixSec int64) string {
	return time.Unix(unixSec, 0).UTC().Format("2006-01-02 15:04")
}

func strVal(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// AuthTest calls auth.test and returns the team_id and bot_user_id the token belongs to.
func (c *Client) AuthTest(ctx context.Context) (teamID, botUserID string, err error) {
	resp, err := c.apiCall(ctx, "auth.test", map[string]string{})
	if err != nil {
		return "", "", err
	}
	teamID, _ = resp["team_id"].(string)
	botUserID, _ = resp["user_id"].(string)
	return teamID, botUserID, nil
}

// TeamInfo wraps team.info. Returns (domain, largeIconURL, smallIconURL).
// Slack's largest icon is image_230; we also return image_132 for the
// smaller manifest slot. Either URL may be empty if the workspace uses
// Slack's default gradient avatar.
func (c *Client) TeamInfo(ctx context.Context) (domain, iconLargeURL, iconSmallURL string, err error) {
	resp, err := c.apiCall(ctx, "team.info", map[string]string{})
	if err != nil {
		return "", "", "", err
	}
	team, _ := resp["team"].(map[string]any)
	domain, _ = team["domain"].(string)
	if icon, ok := team["icon"].(map[string]any); ok {
		if isDefault, _ := icon["image_default"].(bool); !isDefault {
			iconLargeURL, _ = icon["image_230"].(string)
			iconSmallURL, _ = icon["image_132"].(string)
		}
	}
	return domain, iconLargeURL, iconSmallURL, nil
}

func (c *Client) apiFormCall(ctx context.Context, method string, params map[string]string) (map[string]any, error) {
	form := make(url.Values)
	for k, v := range params {
		form.Set(k, v)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", method, err)
	}
	defer resp.Body.Close()

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	if ok, _ := result["ok"].(bool); !ok {
		errMsg, _ := result["error"].(string)
		return nil, &APIError{Method: method, Code: errMsg}
	}

	return result, nil
}

func (c *Client) apiCall(ctx context.Context, method string, payload any) (map[string]any, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshaling payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", method, err)
	}
	defer resp.Body.Close()

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	if ok, _ := result["ok"].(bool); !ok {
		errMsg, _ := result["error"].(string)
		return nil, &APIError{Method: method, Code: errMsg}
	}

	return result, nil
}

// ChannelInfo is a channel the bot can see, for admin pickers.
type ChannelInfo struct {
	ID   string
	Name string
	// IsMember reports whether the bot is in the channel. It matters because
	// chat.postMessage to a public channel the bot has not joined fails with
	// not_in_channel — so a picker that hides this produces a channel you can
	// select and then silently cannot post to.
	IsMember  bool
	IsPrivate bool
}

// ListChannels returns the workspace's public and private channels, paginated.
// Needs channels:read and groups:read, both already in the install scopes.
// Archived channels are excluded — you cannot post to one.
func (c *Client) ListChannels(ctx context.Context) ([]ChannelInfo, error) {
	var out []ChannelInfo
	cursor := ""
	for {
		params := map[string]string{
			"limit":            "200",
			"exclude_archived": "true",
			"types":            "public_channel,private_channel",
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := c.apiFormCall(ctx, "conversations.list", params)
		if err != nil {
			return nil, err
		}
		channels, _ := resp["channels"].([]any)
		for _, raw := range channels {
			ch, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id, _ := ch["id"].(string)
			name, _ := ch["name"].(string)
			isMember, _ := ch["is_member"].(bool)
			isPrivate, _ := ch["is_private"].(bool)
			if id == "" {
				continue
			}
			out = append(out, ChannelInfo{ID: id, Name: name, IsMember: isMember, IsPrivate: isPrivate})
		}
		meta, _ := resp["response_metadata"].(map[string]any)
		cursor, _ = meta["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	return out, nil
}
