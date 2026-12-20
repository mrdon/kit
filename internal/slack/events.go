package slack

import "encoding/json"

// OuterEvent is the top-level envelope Slack sends to the Events API endpoint.
type OuterEvent struct {
	Token     string          `json:"token"`
	TeamID    string          `json:"team_id"`
	Type      string          `json:"type"`
	Challenge string          `json:"challenge"`
	Event     json.RawMessage `json:"event"`
	// APIAppID is the app the event was delivered to, and Authorizations
	// the installs it was delivered for: together, who "Kit" is in this
	// workspace, without a lookup.
	APIAppID       string          `json:"api_app_id"`
	Authorizations []Authorization `json:"authorizations"`
}

// Authorization is one install an event was delivered for.
type Authorization struct {
	UserID string `json:"user_id"`
	IsBot  bool   `json:"is_bot"`
}

// MentionDropReason says why an app_mention must not be answered, or ""
// when it may be. Kit's own post is one: its bot user wrote it, or the
// post carries Kit's own app id (which a post under an agent's persona
// does, whatever name it shows), and answering it would be Kit talking
// to itself. Another app's post is treated like a person's, but only
// when it says which app it is: a bot post with no app id could be
// Kit's own, so it is dropped rather than risk a loop.
func (o *OuterEvent) MentionDropReason() string {
	var ev struct {
		User       string `json:"user"`
		BotID      string `json:"bot_id"`
		AppID      string `json:"app_id"`
		BotProfile struct {
			AppID string `json:"app_id"`
		} `json:"bot_profile"`
	}
	if err := json.Unmarshal(o.Event, &ev); err != nil {
		return ""
	}
	const own = "posted by Kit itself"
	if o.APIAppID != "" && (ev.AppID == o.APIAppID || ev.BotProfile.AppID == o.APIAppID) {
		return own
	}
	for _, a := range o.Authorizations {
		if a.IsBot && a.UserID != "" && a.UserID == ev.User {
			return own
		}
	}
	if ev.BotID != "" && ev.AppID == "" && ev.BotProfile.AppID == "" {
		return "a bot post with no app id to tell whose it is"
	}
	return ""
}

// SentByThisApp reports whether the inner event is a post by Kit itself.
func (o *OuterEvent) SentByThisApp() bool {
	return o.MentionDropReason() == "posted by Kit itself"
}

// InnerEvent is the common fields across all Slack event types.
type InnerEvent struct {
	Type    string `json:"type"`
	SubType string `json:"subtype"`
	BotID   string `json:"bot_id"`
}

// MessageEvent represents a message event from Slack.
type MessageEvent struct {
	Type        string `json:"type"`
	SubType     string `json:"subtype"`
	BotID       string `json:"bot_id"`
	User        string `json:"user"`
	Text        string `json:"text"`
	Timestamp   string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	Channel     string `json:"channel"`
	ChannelID   string `json:"channel_id"`
	ChannelType string `json:"channel_type"` // "channel", "group", "im", "mpim"
	TeamID      string `json:"team_id"`
	Files       []File `json:"files"`
}

// File represents a Slack file attachment.
type File struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimetype"`
	FileType string `json:"filetype"`
	URL      string `json:"url_private_download"`
}

// AppMentionEvent represents an app_mention event from Slack.
type AppMentionEvent struct {
	Type      string `json:"type"`
	SubType   string `json:"subtype"`
	BotID     string `json:"bot_id"`
	User      string `json:"user"`
	Text      string `json:"text"`
	Timestamp string `json:"ts"`
	ThreadTS  string `json:"thread_ts"`
	Channel   string `json:"channel"`
	TeamID    string `json:"team_id"`
	Files     []File `json:"files"`
}

// ShouldProcess returns true if this message event should be processed by the agent.
func (m *MessageEvent) ShouldProcess() bool {
	// Ignore bot messages
	if m.BotID != "" {
		return false
	}
	// Ignore subtypes (message_changed, message_deleted, etc.)
	if m.SubType != "" {
		return false
	}
	return true
}

// ThreadTimestamp returns the thread_ts for replying. If the message is not in
// a thread, it returns the message's own ts to start a new thread.
func (m *MessageEvent) ThreadTimestamp() string {
	if m.ThreadTS != "" {
		return m.ThreadTS
	}
	return m.Timestamp
}

// mentionDeniedSubtypes are the app_mention subtypes that are never
// someone asking Kit something: the re-delivery of an edited or deleted
// message. Every other subtype is let through: a mention that carries an
// upload arrives as "file_share", a reply also sent to the channel as
// "thread_broadcast", and another app's post (a Workflow Builder step
// that says "@Kit ...") as "bot_message"; all are ordinary requests.
var mentionDeniedSubtypes = map[string]bool{
	"message_changed": true,
	"message_deleted": true,
}

// DropReason says why a mention should not be processed, or "" when it
// should. Kit's own posts are dropped earlier, by the handler, which has
// the envelope that says who Kit is (OuterEvent.MentionDropReason).
func (a *AppMentionEvent) DropReason() string {
	if mentionDeniedSubtypes[a.SubType] {
		return "subtype " + a.SubType
	}
	return ""
}

// ShouldProcess reports whether a mention should be processed.
func (a *AppMentionEvent) ShouldProcess() bool {
	return a.DropReason() == ""
}

// ThreadTimestamp returns the thread_ts for replying.
func (a *AppMentionEvent) ThreadTimestamp() string {
	if a.ThreadTS != "" {
		return a.ThreadTS
	}
	return a.Timestamp
}
