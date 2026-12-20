package agent

// A subagent: a short, fresh-context loop run inside one tool call of a
// named agent's run (docs/agent-tasks-and-subagents.md, section 5). It is
// not a Session of its own and not a run: its turns are recorded as
// subagent events in the parent's session, so they live and die with the
// parent's transcript (and with the parent's visibility rules), and the
// parent's history replay never sees them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// SubagentInput is one subagent call. The caller (the agents app) has
// already decided the tools, model and turn cap are allowed; this loop
// only runs them.
type SubagentInput struct {
	Tenant *models.Tenant
	User   *models.User
	// Session is the parent run's session: where the transcript goes.
	Session *models.Session
	// Job is the parent's job context. The subagent acts as the same
	// caller (same subject, same run task, same job, hence the same
	// sandbox); only its tool policy is replaced.
	Job *JobContext
	// Slack, Channel, ThreadTS and MessageTS are the parent's: a read tool
	// that looks at Slack needs the same client the parent has.
	Slack     *kitslack.Client
	Channel   string
	ThreadTS  string
	MessageTS string
	// Preset names the skill preset the call came from ("skill/name"), for
	// the transcript. Empty for a free-form call.
	Preset string
	// CallID is the parent's tool_use id for this call; it tags every
	// recorded event so one call's turns can be told from another's.
	CallID string

	Model string
	// System is the full system prompt; Instructions is the part of it the
	// caller wrote, which is what the transcript keeps a preview of.
	System       string
	Instructions string
	Input        string
	Tools        []string
	MaxTurns     int

	// OnUsage receives each model response's usage, so the parent can
	// charge it to its own run.
	OnUsage func(model string, u anthropic.Usage)
	// BeforeTurn runs before every model call; an error ends the
	// subagent with it (the parent's budget is spent).
	BeforeTurn func(ctx context.Context) error
}

// SubagentResult is how a subagent ended.
type SubagentResult struct {
	// Text is its final answer (or, at the turn cap, the last thing it
	// said).
	Text     string
	Turns    int
	HitLimit bool
}

// ErrSubagentUnfinished marks a subagent that stopped without an answer.
var ErrSubagentUnfinished = errors.New("the subagent ended without an answer")

// RunSubagent runs the loop. The error return means the subagent could
// not run or was stopped (a model failure, BeforeTurn refusing); a
// subagent that merely ran out of turns comes back with HitLimit set.
func (a *Agent) RunSubagent(ctx context.Context, in SubagentInput) (SubagentResult, error) {
	// The parent's context already carries its tenant's key; say so again
	// here, since this is a model call site of its own.
	ctx = llmkeys.StampTenant(ctx, in.Tenant.ID)
	ec := a.subagentExecContext(ctx, in)
	reg := tools.NewRegistry(ctx, ec.Caller(), true)
	reg.RestrictToTools(in.Tools)
	// A tool that would file an approval card has no place here, whatever
	// the caller let through.
	reg.DropGatedTools()
	reg.LoadAllUpFront()
	defs := withoutApprovalParam(reg.DefinitionsFor(ec.Caller()))

	rec := subagentRecorder{ctx: context.WithoutCancel(ctx), a: a, in: in}
	rec.event("start", map[string]any{
		"model": in.Model, "tools": in.Tools, "max_turns": in.MaxTurns, "preset": in.Preset,
		"instructions_chars": utf8.RuneCountInString(in.Instructions), "instructions_preview": clip(in.Instructions, subagentPreviewRunes),
		"input_chars": utf8.RuneCountInString(in.Input), "input_preview": clip(in.Input, subagentPreviewRunes),
	})
	res, err := a.subagentLoop(ctx, in, ec, reg, defs, rec)
	end := map[string]any{"turns": res.Turns, "hit_limit": res.HitLimit, "text": res.Text}
	if err != nil {
		end["error"] = err.Error()
	}
	rec.event("end", end)
	return res, err
}

// subagentExecContext builds the context the subagent's tools run in: the
// parent's, with only the tool list narrowed. The parent's policy is kept
// (its forced gates and pinned arguments), and so are its gate banner,
// subject and Slack coordinates.
func (a *Agent) subagentExecContext(ctx context.Context, in SubagentInput) *tools.ExecContext {
	job := *in.Job
	var policy models.Policy
	if in.Job.Policy != nil {
		policy = *in.Job.Policy
	}
	allowed := slices.Clone(in.Tools)
	policy.AllowedTools = &allowed
	job.Policy = &policy
	return a.buildExecContext(ctx, RunInput{
		Tenant: in.Tenant, User: in.User, Session: in.Session, Job: &job,
		Slack: in.Slack, Channel: in.Channel, ThreadTS: in.ThreadTS, MessageTS: in.MessageTS,
	})
}

// subagentPreviewRunes is how much of a subagent's instructions and input
// its transcript keeps: enough to tell calls apart without copying a
// whole document into the session a second time.
const subagentPreviewRunes = 500

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func (a *Agent) subagentLoop(ctx context.Context, in SubagentInput, ec *tools.ExecContext, reg *tools.Registry, defs []anthropic.Tool, rec subagentRecorder) (SubagentResult, error) {
	var res SubagentResult
	system := []anthropic.SystemBlock{{Type: "text", Text: in.System, CacheControl: anthropic.Ephemeral()}}
	messages := []anthropic.Message{{Role: "user", Content: []anthropic.Content{{Type: "text", Text: in.Input}}}}
	for res.Turns < in.MaxTurns {
		if in.BeforeTurn != nil {
			if err := in.BeforeTurn(ctx); err != nil {
				return res, err
			}
		}
		res.Turns++
		resp, err := a.llm.CreateMessage(ctx, &anthropic.Request{
			Model: in.Model, MaxTokens: maxTokens, System: system, Messages: messages,
			Tools: defs, CacheControl: anthropic.Ephemeral(),
		})
		if err != nil {
			return res, fmt.Errorf("llm call: %w", err)
		}
		if in.OnUsage != nil {
			in.OnUsage(in.Model, resp.Usage)
		}
		if text := strings.TrimSpace(resp.TextContent()); text != "" {
			res.Text = text
		}
		rec.event("turn", map[string]any{"content": resp.Content, "stop_reason": resp.StopReason})
		messages = append(messages, anthropic.Message{Role: "assistant", Content: resp.Content})
		if len(resp.ToolUses()) == 0 && resp.StopReason != "max_tokens" {
			return res, nil
		}
		results := cutOffReply(resp)
		if resp.StopReason != "max_tokens" {
			results = a.subagentTools(ec, reg, resp)
		}
		rec.event("tool_results", map[string]any{"content": withoutImages(results)})
		messages = append(messages, anthropic.Message{Role: "user", Content: results})
	}
	res.HitLimit = true
	return res, nil
}

// subagentTools runs the tool calls of one turn, in order. The subagent's
// registry holds only what it was allowed, but each call is also run
// under a policy naming exactly that list, and a call that would halt on
// an approval card is refused outright.
func (a *Agent) subagentTools(ec *tools.ExecContext, reg *tools.Registry, resp *anthropic.Response) []anthropic.Content {
	var results []anthropic.Content
	for _, use := range resp.ToolUses() {
		input, _ := json.Marshal(use.Input)
		// No call asks for a person's approval from in here.
		_, input = services.ReadRequireApproval(input)
		if ec.OnToolCall != nil {
			ec.OnToolCall(use.Name)
		}
		res, err := safeExecute(reg, ec, use.Name, input)
		out := res.Output
		switch {
		case err != nil:
			out = "Error: " + err.Error()
		case res.Halted:
			out = "Error: " + use.Name + " is not available to a subagent."
		}
		ec.TakeFailed()
		results = append(results, toolResultBlock(use.ID, out, res.Images))
	}
	return results
}

// safeExecute runs one tool call and turns a panic in it into an error
// result: a bug in a tool must cost the subagent that call, not the
// process the run is in.
func safeExecute(reg *tools.Registry, ec *tools.ExecContext, name string, input json.RawMessage) (res tools.ExecResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("subagent tool panicked", "tool", name, "panic", p, "stack", string(debug.Stack()))
			res, err = tools.ExecResult{}, fmt.Errorf("%s failed unexpectedly (an internal error, not something you did)", name)
		}
	}()
	return reg.ExecuteWithResult(ec, name, input)
}

// withoutApprovalParam removes the require_approval argument the registry
// adds to every tool: a subagent cannot ask anyone to approve a call.
func withoutApprovalParam(defs []anthropic.Tool) []anthropic.Tool {
	out := make([]anthropic.Tool, len(defs))
	for i, d := range defs {
		out[i] = d
		full, _ := d.InputSchema.(map[string]any)
		props, _ := full["properties"].(map[string]any)
		if _, has := props[services.RequireApprovalField]; !has {
			continue
		}
		schema := make(map[string]any, len(full))
		maps.Copy(schema, full)
		cleaned := make(map[string]any, len(props))
		for k, v := range props {
			if k != services.RequireApprovalField {
				cleaned[k] = v
			}
		}
		schema["properties"] = cleaned
		out[i].InputSchema = schema
	}
	return out
}

// subagentRecorder writes a subagent's events into the parent's session.
type subagentRecorder struct {
	// ctx outlives a shutdown: the end of a call is worth recording then.
	ctx context.Context
	a   *Agent
	in  SubagentInput
}

func (r subagentRecorder) event(phase string, data map[string]any) {
	data["call_id"], data["phase"] = r.in.CallID, phase
	data["at"] = time.Now().UTC().Format(time.RFC3339)
	_ = models.AppendSessionEvent(r.ctx, r.a.pool,
		r.in.Tenant.ID, r.in.Session.ID, models.EventTypeSubagent, data)
}
