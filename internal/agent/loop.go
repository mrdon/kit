package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

// runState is what one run carries between iterations of the loop.
type runState struct {
	ec       *tools.ExecContext
	registry *tools.Registry
	status   *statusTracker
	messages []anthropic.Message
	system   []anthropic.SystemBlock
	toolDefs []anthropic.Tool
	modelID  string
	usage    usageTotals
	// sentMessage is true once the user has been answered, by a terminal
	// tool or by the model's closing text.
	sentMessage bool
	result      RunResult
}

// prepareRun builds the registry, records the incoming message and
// assembles the first request. It may rewrite in.UserText (the attachment
// manifest), which is why in is a pointer.
func (a *Agent) prepareRun(ctx context.Context, in *RunInput) *runState {
	st := &runState{ec: a.buildExecContext(ctx, *in)}
	caller := st.ec.Caller()
	st.registry = tools.NewRegistry(ctx, caller, in.Session.BotInitiated && !in.ThreadReply)
	if in.DropGatedTools {
		st.registry.DropGatedTools()
	}
	if len(in.WidgetAllowedTools) > 0 {
		st.registry.RestrictToTools(in.WidgetAllowedTools)
	}
	if len(in.OnlyTools) > 0 {
		st.registry.RestrictToTools(in.OnlyTools)
		st.registry.LoadAllUpFront()
	}

	if in.Job == nil && !strings.HasPrefix(in.Channel, "web:") {
		st.status = newStatusTracker(in.Slack, in.Channel, in.ThreadTS)
		st.status.update(ctx, "Thinking...")
	}

	if in.Job == nil && !in.WidgetMode {
		st.ec.AllowTyped(in.TypedText)
	}

	// Append a cheap attachment manifest to the user text so the model
	// knows what's attached and can fetch it via read_attachment. Folding
	// it into UserText means it's both persisted (replay) and sent live.
	if manifest := attachmentManifest(in.Attachments); manifest != "" {
		in.UserText = in.UserText + "\n\n" + manifest
	}

	msgEvent := map[string]any{
		"text":    in.UserText,
		"channel": in.Channel,
	}
	if in.User != nil {
		msgEvent["user_id"] = in.User.ID
	}
	if len(in.Attachments) > 0 {
		msgEvent["attachments"] = in.Attachments
	}

	// History first, then the event: buildInitialMessages rebuilds from
	// every stored event and appends the live message itself, so an
	// event written before it would put this message in the request twice.
	st.messages = a.buildInitialMessages(ctx, *in)
	_ = models.AppendSessionEvent(ctx, a.pool, in.Tenant.ID, in.Session.ID, models.EventTypeMessageReceived, msgEvent)
	st.system = a.buildSystemPrompt(ctx, *in)
	st.toolDefs = buildToolDefs(st.registry, caller)
	st.modelID = in.Model
	if st.modelID == "" {
		st.modelID = anthropic.ModelHaiku()
	}
	return st
}

// step runs one iteration: a model call and whatever tools it asked for.
// stop is true when the loop should end.
func (a *Agent) step(ctx context.Context, in RunInput, st *runState, i int) (stop bool, err error) {
	tenant, session := in.Tenant, in.Session
	iterStart := time.Now()
	if st.status != nil {
		st.status.update(ctx, "Thinking...")
	}
	if st.ec.OnIteration != nil {
		st.ec.OnIteration()
	}

	resp, err := a.callLLM(ctx, tenant.ID, session.ID, st.modelID, st.system, st.messages, st.toolDefs, i, iterStart)
	if err != nil {
		return true, err
	}
	st.usage.add(&resp.Usage)
	if in.OnUsage != nil {
		in.OnUsage(st.modelID, resp.Usage)
	}

	if resp.StopReason == "end_turn" && len(resp.ToolUses()) == 0 {
		st.result.FinalText = resp.TextContent()
		if a.handleEndTurn(ctx, st.ec, in, resp) {
			st.sentMessage = true
		}
		return true, nil
	}

	_ = models.AppendSessionEvent(ctx, a.pool, tenant.ID, session.ID, models.EventTypeAssistantTurn, map[string]any{
		"content": resp.Content,
	})
	st.messages = append(st.messages, anthropic.Message{Role: "assistant", Content: resp.Content})

	if resp.StopReason == "max_tokens" {
		slog.Warn("agent reply hit max_tokens", "session_id", session.ID, "iteration", i, "tool_uses", len(resp.ToolUses()))
		results := cutOffReply(resp)
		_ = models.AppendSessionEvent(ctx, a.pool, tenant.ID, session.ID, models.EventTypeToolResults, map[string]any{
			"content": results,
		})
		st.messages = append(st.messages, anthropic.Message{Role: "user", Content: results})
		return false, nil
	}

	if resp.StopReason != "tool_use" {
		return false, nil
	}
	toolResults, terminal, halted := a.executeTools(st, resp, in)
	if terminal {
		st.sentMessage = true
		st.result.Terminal = true
	}
	_ = models.AppendSessionEvent(ctx, a.pool, tenant.ID, session.ID, models.EventTypeToolResults, map[string]any{
		"content": withoutImages(toolResults),
	})
	st.messages = append(st.messages, anthropic.Message{Role: "user", Content: toolResults})
	if halted && in.StopOnHalt {
		st.result.Halted = true
		return true, nil
	}
	return st.sentMessage, nil
}

// limitSummary asks the model, once and without running any tool it might
// still call, to say where the work stands. Used when a run has spent its
// iterations: whoever picks the work up needs to know what is done and
// what is left. Returns "" if the call fails or the model says nothing.
func (a *Agent) limitSummary(ctx context.Context, in RunInput, st *runState, iteration int) string {
	_ = models.AppendSessionEvent(ctx, a.pool, in.Tenant.ID, in.Session.ID, models.EventTypeMessageReceived, map[string]any{
		"text":    in.LimitPrompt,
		"channel": in.Channel,
	})
	messages := append(slices.Clone(st.messages), anthropic.Message{
		Role:    "user",
		Content: []anthropic.Content{{Type: "text", Text: in.LimitPrompt}},
	})
	resp, err := a.callLLM(ctx, in.Tenant.ID, in.Session.ID, st.modelID, st.system, messages, st.toolDefs, iteration, time.Now())
	if err != nil {
		return ""
	}
	st.usage.add(&resp.Usage)
	if in.OnUsage != nil {
		in.OnUsage(st.modelID, resp.Usage)
	}
	return strings.TrimSpace(resp.TextContent())
}

// usageTotals accumulates token counts across iterations of one run.
type usageTotals struct {
	in, out, cacheRead, cacheWrite int
}

func (u *usageTotals) add(x *anthropic.Usage) {
	u.in += x.InputTokens
	u.out += x.OutputTokens
	u.cacheRead += x.CacheReadInputTokens
	u.cacheWrite += x.CacheCreationInputTokens
}

func (a *Agent) buildExecContext(ctx context.Context, in RunInput) *tools.ExecContext {
	ec := &tools.ExecContext{
		Ctx:         ctx,
		Pool:        a.pool,
		Slack:       in.Slack,
		Fetcher:     a.fetcher,
		Tenant:      in.Tenant,
		User:        in.User,
		Session:     in.Session,
		Channel:     in.Channel,
		ThreadTS:    in.ThreadTS,
		MessageTS:   in.MessageTS,
		Svc:         a.svc,
		LLM:         a.llm,
		Responder:   in.Responder,
		OnToolCall:  in.OnToolCall,
		OnIteration: in.OnIteration,
		WidgetMode:  in.WidgetMode,
		Device:      in.Device,
	}
	if in.Job == nil {
		return ec
	}
	if in.Job.ID != (uuid.UUID{}) {
		jobID := in.Job.ID
		ec.TaskID = &jobID
		ec.JobLabel = in.Job.Label
		if ec.JobLabel == "" {
			ec.JobLabel = services.AgentLabel(in.Job.Description)
		}
	}
	if in.Job.Policy != nil {
		ec.JobPolicy = in.Job.Policy
	}
	ec.GateRoleScopes = in.Job.GateRoleScopes
	ec.GateResumeOnSkip = in.Job.GateResumeOnSkip
	ec.SubjectUserID = in.Job.SubjectUserID
	ec.RunTaskID = in.Job.RunTaskID
	ec.GateBanner = in.Job.GateBanner
	return ec
}

func (a *Agent) buildInitialMessages(ctx context.Context, in RunInput) []anthropic.Message {
	messages := a.rebuildHistory(ctx, in.Tenant, in.Session, historyOptions{
		windowPairs:     in.HistoryWindow,
		dropToolResults: in.HistoryWindow > 0,
	})
	currentTime := fmt.Sprintf("[Current time: %s UTC]", time.Now().UTC().Format("2006-01-02T15:04"))
	return append(messages, anthropic.Message{
		Role:    "user",
		Content: []anthropic.Content{{Type: "text", Text: currentTime + "\n" + in.UserText}},
	})
}

func (a *Agent) buildSystemPrompt(ctx context.Context, in RunInput) []anthropic.SystemBlock {
	var p SystemPrompt
	switch {
	case in.WidgetMode:
		p = buildWidgetSystemPrompt(ctx, a.pool, in.Tenant, in.UserText)
	case in.Device != nil:
		p = buildDeviceSystemPrompt(ctx, a.pool, in.Tenant, in.Device, in.UserText)
	default:
		p = buildSystemPrompt(ctx, a.pool, a.baseURL, in.Tenant, in.User, in.Job, in.UserText, hasMemoryTools(in))
	}
	if in.SystemSuffix != "" {
		p.Stable += "\n\n" + in.SystemSuffix
	}
	blocks := []anthropic.SystemBlock{{
		Type:         "text",
		Text:         p.Stable,
		CacheControl: anthropic.Ephemeral(),
	}}
	if p.Facts != "" {
		// After the cache breakpoint on purpose: these are picked for
		// this message, and must not be part of what the next message
		// has to match to reuse the cache.
		blocks = append(blocks, anthropic.SystemBlock{Type: "text", Text: p.Facts})
	}
	return blocks
}

// buildToolDefs assembles the per-request tool list: registry tools
// (with DeferLoading set per the always-loaded set) followed by the
// server-side tool_search_tool. We let the system block's existing
// cache_control mark the cache boundary; a tool-block cache_control
// here didn't seem to trigger writes in initial testing.
func buildToolDefs(registry *tools.Registry, caller *services.Caller) []anthropic.Tool {
	defs := registry.DefinitionsFor(caller)
	if registry.AllUpFront() {
		// Nothing is deferred, so there is nothing for tool search to find.
		return defs
	}
	defs = append(defs, anthropic.ToolSearchRegex())
	return defs
}

func countLoadedDeferred(defs []anthropic.Tool) (loaded, deferred int) {
	for _, t := range defs {
		if t.DeferLoading {
			deferred++
		} else {
			loaded++
		}
	}
	return
}

func (a *Agent) callLLM(ctx context.Context, tenantID, sessionID uuid.UUID, modelID string, system []anthropic.SystemBlock, messages []anthropic.Message, toolDefs []anthropic.Tool, iteration int, iterStart time.Time) (*anthropic.Response, error) {
	loaded, deferred := countLoadedDeferred(toolDefs)
	_ = models.AppendSessionEvent(ctx, a.pool, tenantID, sessionID, models.EventTypeLLMRequest, map[string]any{
		"model":               modelID,
		"iteration":           iteration,
		"tool_count_loaded":   loaded,
		"tool_count_deferred": deferred,
	})
	resp, err := a.llm.CreateMessage(ctx, &anthropic.Request{
		Model:        modelID,
		MaxTokens:    maxTokens,
		System:       system,
		Messages:     messages,
		Tools:        toolDefs,
		CacheControl: anthropic.Ephemeral(),
	})
	if err != nil {
		slog.Error("llm call failed", "error", err, "iteration", iteration)
		_ = models.AppendSessionEvent(ctx, a.pool, tenantID, sessionID, models.EventTypeError, map[string]any{
			"error":     err.Error(),
			"iteration": iteration,
		})
		return nil, fmt.Errorf("llm call: %w", err)
	}
	_ = models.AppendSessionEvent(ctx, a.pool, tenantID, sessionID, models.EventTypeLLMResponse, map[string]any{
		"model":                       resp.Model,
		"stop_reason":                 resp.StopReason,
		"input_tokens":                resp.Usage.InputTokens,
		"output_tokens":               resp.Usage.OutputTokens,
		"cache_creation_input_tokens": resp.Usage.CacheCreationInputTokens,
		"cache_read_input_tokens":     resp.Usage.CacheReadInputTokens,
		"duration_ms":                 time.Since(iterStart).Milliseconds(),
		"iteration":                   iteration,
	})
	return resp, nil
}

// handleEndTurn emits any trailing assistant text. Bot-initiated runs
// (scheduled jobs, decision resolves) post via explicit tools, so any
// stray final text is a terse "Done." and is dropped. Returns true if a
// message was sent to the user.
func (a *Agent) handleEndTurn(ctx context.Context, ec *tools.ExecContext, in RunInput, resp *anthropic.Response) bool {
	text := resp.TextContent()
	if text == "" || in.Session.BotInitiated {
		return false
	}
	_ = models.AppendSessionEvent(ctx, a.pool, in.Tenant.ID, in.Session.ID, models.EventTypeAssistantTurn, map[string]any{
		"content": resp.Content,
	})
	if ec.Responder != nil {
		return ec.Responder.Send(ctx, text) == nil
	}
	_ = in.Slack.PostMessage(ctx, in.Channel, in.ThreadTS, text)
	return true
}

// skipReason says why a tool call in a batch must not run, or "" when it
// should: an earlier call halted the turn at a gate; a TerminalOnly
// run already ended on an earlier call (an agent's finish_task_run) and
// nothing after that may act under it; or the call is the one that ends a
// TerminalOnly run and an earlier call in the batch failed. The model
// wrote its closing summary before it saw that failure, so ending the run
// on it would record something that did not happen (a card that was never
// created): it gets the error and another turn instead.
func skipReason(b batchState, name string, in RunInput) string {
	switch {
	case b.halted:
		return "skipped — prior tool halted this turn"
	case b.terminal && len(in.TerminalOnly) > 0:
		return "skipped — the run had already finished"
	case b.failed != "" && slices.Contains(in.TerminalOnly, name):
		return fmt.Sprintf("not run: %s failed above; fix it, then call %s in its own turn", b.failed, name)
	}
	return ""
}

// batchState is what the calls already made in one assistant turn mean
// for the ones after them.
type batchState struct {
	terminal, halted bool
	// failed names the first tool in the batch that returned an error.
	failed string
}

// executeTools runs each tool_use block in resp.Content, collects tool_result
// blocks, and reports whether any tool was terminal (i.e. already posted the
// final message, so the loop should stop).
//
// If any tool returns Halted=true (the PolicyGate path minted a decision
// card instead of running the handler), we short-circuit the remaining
// tool_use blocks with synthetic "skipped" tool_results. The Anthropic
// API contract requires every tool_use in an assistant turn to be paired
// with a tool_result in the next user turn, so we must emit *something*
// for each remaining ID, but we don't want to run more tools under the
// agent's now-false belief that the halted tool succeeded.
func (a *Agent) executeTools(st *runState, resp *anthropic.Response, in RunInput) (results []anthropic.Content, terminal, halted bool) {
	ec, registry, status := st.ec, st.registry, st.status
	sessionID := ec.Session.ID
	var failed string

	for _, toolUse := range resp.ToolUses() {
		inputJSON, _ := json.Marshal(toolUse.Input)

		if why := skipReason(batchState{terminal: terminal, halted: halted, failed: failed}, toolUse.Name, in); why != "" {
			// Emit a synthetic tool_result so the API accepts the
			// message pairing, but don't invoke the tool.
			results = append(results, anthropic.Content{Type: "tool_result", ToolUseID: toolUse.ID, Content: why})
			continue
		}

		slog.Info("executing tool", "tool", toolUse.Name, "input", string(inputJSON), "session_id", sessionID)

		if status != nil {
			status.addTool(ec.Ctx, toolUse.Name)
		}
		if ec.OnToolCall != nil {
			ec.OnToolCall(toolUse.Name)
		}

		res, err := registry.ExecuteWithResult(ec, toolUse.Name, inputJSON)
		result := res.Output
		// A call can also fail in an ordinary result (a sandbox command
		// that exited non-zero): it holds a finish call back the same way.
		if (ec.TakeFailed() || err != nil) && failed == "" {
			failed = toolUse.Name
		}
		if err != nil {
			slog.Error("tool execution failed", "tool", toolUse.Name, "error", err, "session_id", sessionID)
			result = "Error: " + err.Error()
		} else {
			slog.Info("tool result", "tool", toolUse.Name, "result", result, "halted", res.Halted, "session_id", sessionID)
		}

		results = append(results, toolResultBlock(toolUse.ID, result, res.Images))

		if res.Halted {
			// The gate fired. Remaining tools in this same tool_use
			// batch get synthetic "skipped" results (via the halted
			// flag above). We deliberately do NOT mark the turn
			// terminal: the LLM needs one more iteration to tell the
			// user their action was queued for approval, per the
			// HALTED rule in the system prompt. (A StopOnHalt run ends
			// here instead; see step.)
			halted = true
			continue
		}

		if isTerminalCall(registry, in, toolUse.Name, inputJSON, err) {
			terminal = true
		}
	}
	return results, terminal, halted
}

// isTerminalCall reports whether a finished tool call ends the loop. By
// default that is the tool's own Terminal flag. A run with TerminalOnly
// ends only on a successful call to one of the tools it names: a failed
// finish call has to be retried, not treated as the end.
func isTerminalCall(registry *tools.Registry, in RunInput, name string, input json.RawMessage, err error) bool {
	if len(in.TerminalOnly) > 0 {
		return err == nil && slices.Contains(in.TerminalOnly, name)
	}
	return registry.IsTerminal(name, input, in.Channel)
}

func (a *Agent) sendFallback(ctx context.Context, ec *tools.ExecContext, in RunInput) {
	fallback := "I'm sorry, I wasn't able to process your request. Please try again."
	if ec.Responder != nil {
		_ = ec.Responder.Send(ctx, fallback)
		return
	}
	_ = in.Slack.PostMessage(ctx, in.Channel, in.ThreadTS, fallback)
}

// sendKeyRejectedNotice tells the person who wrote that Kit can't answer
// because Anthropic rejected the workspace's own API key. It is a fixed
// message: no model call can be made to write one. Without it the person
// gets silence, and an admin trying to fix the key by asking Kit gets
// nowhere, so it says where the fix is.
func (a *Agent) sendKeyRejectedNotice(ctx context.Context, ec *tools.ExecContext, in RunInput, rejected *anthropic.KeyRejectedError) {
	notice := fmt.Sprintf("I can't answer right now: Anthropic rejected this workspace's own API key (ending %s). "+
		"An admin can replace or remove it on the Integrations page in Kit's web console", rejected.Key.Suffix)
	if u := llmkeys.IntegrationsURL(a.baseURL, in.Tenant.Slug); u != "" {
		notice += ": " + u
	} else {
		notice += "."
	}
	notice += " I can't help with that in chat until the key works."
	if ec != nil && ec.Responder != nil {
		_ = ec.Responder.Send(ctx, notice)
		return
	}
	if in.Slack != nil {
		_ = in.Slack.PostMessage(ctx, in.Channel, in.ThreadTS, notice)
	}
}
