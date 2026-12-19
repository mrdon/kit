package agent

import (
	"context"
	"log/slog"
	"strings"

	kitslack "github.com/mrdon/kit/internal/slack"
)

// statusTracker posts and updates a live status message in Slack.
type statusTracker struct {
	slack    *kitslack.Client
	channel  string
	threadTS string
	msgTS    string // timestamp of the status message
	tools    []string
}

func newStatusTracker(slack *kitslack.Client, channel, threadTS string) *statusTracker {
	return &statusTracker{slack: slack, channel: channel, threadTS: threadTS}
}

func (s *statusTracker) update(ctx context.Context, status string) {
	text := s.render(status)
	if s.msgTS == "" {
		ts, err := s.slack.PostMessageReturningTS(ctx, s.channel, s.threadTS, text)
		if err != nil {
			slog.Warn("posting status message", "error", err, "channel", s.channel, "thread_ts", s.threadTS)
			return
		}
		s.msgTS = ts
	} else {
		if err := s.slack.UpdateMessage(ctx, s.channel, s.msgTS, text); err != nil {
			slog.Warn("updating status message", "error", err, "channel", s.channel, "msg_ts", s.msgTS)
		}
	}
}

func (s *statusTracker) addTool(ctx context.Context, name string) {
	// Server-side tool search is internal routing, not user-visible work.
	if strings.HasPrefix(name, "tool_search_tool") {
		return
	}
	s.tools = append(s.tools, name)
	s.update(ctx, "")
}

func (s *statusTracker) render(status string) string {
	var b strings.Builder
	for _, t := range s.tools {
		b.WriteString("• `" + t + "`\n")
	}
	if status != "" {
		b.WriteString("_" + status + "_")
	}
	if b.Len() == 0 {
		return "_Thinking..._"
	}
	return b.String()
}

func (s *statusTracker) cleanup(ctx context.Context) {
	if s.msgTS != "" {
		_ = s.slack.DeleteMessage(ctx, s.channel, s.msgTS)
	}
}
