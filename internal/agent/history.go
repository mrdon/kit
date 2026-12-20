package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/models"
)

// historyOptions tunes replay behavior per caller. The defaults (zero
// values) preserve today's full-replay behavior for Slack and job
// callers; the card-chat path sets both to bound memory growth.
type historyOptions struct {
	// windowPairs > 0 caps replayed user/assistant message pairs at the
	// last N (decision_resolved events count as user messages). 0 =
	// unbounded (today's behavior).
	windowPairs int
	// dropToolResults suppresses tool_results replay entirely. Set
	// together with windowPairs for chat paths — tool-result blocks can
	// carry multi-KB echoed args that dominate context on revise loops.
	dropToolResults bool
}

func (a *Agent) rebuildHistory(ctx context.Context, tenant *models.Tenant, session *models.Session, opts historyOptions) []anthropic.Message {
	events, err := models.GetSessionEvents(ctx, a.pool, tenant.ID, session.ID)
	if err != nil {
		slog.Error("loading session history", "error", err)
		return nil
	}

	var messages []anthropic.Message
	for _, evt := range events {
		switch evt.EventType {
		case models.EventTypeMessageReceived:
			var data struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(evt.Data, &data) == nil && data.Text != "" {
				messages = append(messages, anthropic.Message{
					Role:    "user",
					Content: []anthropic.Content{{Type: "text", Text: data.Text}},
				})
			}

		case models.EventTypeAssistantTurn:
			var data struct {
				Content []anthropic.Content `json:"content"`
			}
			if json.Unmarshal(evt.Data, &data) == nil && len(data.Content) > 0 {
				messages = append(messages, anthropic.Message{
					Role:    "assistant",
					Content: data.Content,
				})
			}

		case models.EventTypeToolResults:
			// Chat-path callers drop these from replay; they can carry
			// multi-KB of echoed tool arguments that blow up context on
			// iterated revise loops.
			if opts.dropToolResults {
				continue
			}
			var data struct {
				Content []anthropic.Content `json:"content"`
			}
			if json.Unmarshal(evt.Data, &data) == nil && len(data.Content) > 0 {
				messages = append(messages, anthropic.Message{
					Role:    "user",
					Content: data.Content,
				})
			}

		case models.EventTypeDecisionResolved:
			var data struct {
				CardTitle     string          `json:"card_title"`
				OptionLabel   string          `json:"option_label"`
				ResolvedBy    string          `json:"resolved_by"`
				ToolName      string          `json:"tool_name,omitempty"`
				ToolArguments json.RawMessage `json:"tool_arguments,omitempty"`
				ToolResult    string          `json:"tool_result,omitempty"`
				CardID        string          `json:"card_id,omitempty"`
			}
			if json.Unmarshal(evt.Data, &data) == nil && data.OptionLabel != "" {
				var text string
				switch {
				case data.ToolName != "" && data.ToolResult != "":
					text = fmt.Sprintf(
						"Decision %q was resolved with option %q by %s. "+
							"Tool `%s` executed successfully and returned:\n%s\n\n"+
							"(Call get_decision_tool_result with card_id=%s for the full output if needed.)",
						data.CardTitle, data.OptionLabel, data.ResolvedBy,
						data.ToolName, data.ToolResult, data.CardID,
					)
				case data.ToolName != "":
					text = fmt.Sprintf(
						"Decision %q was resolved with option %q by %s. Tool `%s` executed (no output returned).",
						data.CardTitle, data.OptionLabel, data.ResolvedBy, data.ToolName,
					)
				default:
					text = fmt.Sprintf("Decision %q was resolved with option %q by %s.",
						data.CardTitle, data.OptionLabel, data.ResolvedBy)
				}
				messages = append(messages, anthropic.Message{
					Role:    "user",
					Content: []anthropic.Content{{Type: "text", Text: text}},
				})
			}

		case models.EventTypeMessageSent,
			models.EventTypeLLMRequest,
			models.EventTypeLLMResponse,
			models.EventTypeError,
			models.EventTypeSessionComplete,
			models.EventTypePolicyEnforced,
			models.EventTypeDryRunCaptures,
			models.EventTypeWidgetStarted,
			models.EventTypeSubagent:
			// Diagnostic / telemetry events — not part of the conversation.
		}
	}

	if opts.windowPairs > 0 {
		messages = tailUserAssistantWindow(messages, opts.windowPairs)
	}

	return sanitizeHistory(messages)
}

// tailUserAssistantWindow keeps only the last N user/assistant pairs
// of messages. Counting is approximate — we walk backward from the
// end, counting user-role messages as pair starts; once we've passed N
// user messages we cut everything before that point. Tool_results
// already skipped at the switch level; this just bounds the
// conversation-shaped messages.
func tailUserAssistantWindow(messages []anthropic.Message, n int) []anthropic.Message {
	if n <= 0 || len(messages) == 0 {
		return messages
	}
	// Walk backward: count user-role messages; stop when we've seen n+1
	// (so we keep exactly n pairs worth of context before the current
	// message). The caller appends the *current* user message after
	// this function returns, so we want n prior pairs.
	userSeen := 0
	cut := 0
	for i, message := range slices.Backward(messages) {
		if message.Role == "user" {
			userSeen++
			if userSeen > n {
				cut = i + 1
				break
			}
		}
	}
	if cut == 0 {
		return messages
	}
	return messages[cut:]
}

// sanitizeHistory removes orphaned tool_use/tool_result pairs that would
// cause the API to reject the request. An assistant message with tool_use
// blocks must be immediately followed by a user message with matching
// tool_result blocks.
//
// It also strips server-side blocks (server_tool_use,
// tool_search_tool_result) from assistant messages: those were live
// expansions emitted by the API during the original turn, but on replay
// the client doesn't need to (and shouldn't try to) reassert them — the
// API has the deferred tool registrations directly in the request.
// Thinking blocks go the same way: the API only needs them back within
// the turn that produced them (the live loop keeps those), and a replayed
// one that lost its text or signature on the way through storage is a 400.
func sanitizeHistory(messages []anthropic.Message) []anthropic.Message {
	for i := range messages {
		if messages[i].Role == "assistant" {
			messages[i].Content = stripServerBlocks(messages[i].Content)
		}
	}

	var clean []anthropic.Message
	for i := 0; i < len(messages); i++ {
		msg := messages[i]

		if msg.Role == "assistant" {
			hasToolUse := false
			for _, c := range msg.Content {
				if c.Type == "tool_use" {
					hasToolUse = true
					break
				}
			}
			if hasToolUse {
				if i+1 < len(messages) && hasToolResults(messages[i+1]) {
					clean = append(clean, msg, messages[i+1])
					i++
					continue
				}
				slog.Warn("dropping orphaned tool_use from history", "index", i)
				continue
			}
		}

		clean = append(clean, msg)
	}
	return clean
}

func stripServerBlocks(blocks []anthropic.Content) []anthropic.Content {
	var out []anthropic.Content
	for _, c := range blocks {
		switch c.Type {
		case "server_tool_use", "tool_search_tool_result":
			continue
		}
		if c.IsThinking() {
			continue
		}
		out = append(out, c)
	}
	return out
}

func hasToolResults(msg anthropic.Message) bool {
	if msg.Role != "user" {
		return false
	}
	for _, c := range msg.Content {
		if c.Type == "tool_result" {
			return true
		}
	}
	return false
}
