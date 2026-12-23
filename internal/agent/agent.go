package agent

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/llmkeys"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
	"github.com/mrdon/kit/internal/web"
)

const (
	maxIterations = 10
	// maxTokens is per reply and includes thinking: 4096 left a model that
	// thought about a design no room to write the edit (2026-10-12).
	maxTokens = 16000
)

// Agent runs the observe/reason/act loop for a single message.
type Agent struct {
	pool    *pgxpool.Pool
	llm     *anthropic.Client
	fetcher *web.Fetcher
	svc     *services.Services
	baseURL string
}

// NewAgent creates a new agent instance.
func NewAgent(pool *pgxpool.Pool, llm *anthropic.Client, fetcher *web.Fetcher, baseURL string) *Agent {
	return &Agent{
		pool:    pool,
		llm:     llm,
		fetcher: fetcher,
		svc:     services.New(pool, nil, baseURL, nil),
		baseURL: baseURL,
	}
}

// LLM exposes the Anthropic client so MCP wiring that doesn't route through
// the agent loop (e.g. the MCP create_task handler running the Haiku model
// classifier) can share one client instead of constructing its own.
func (a *Agent) LLM() *anthropic.Client { return a.llm }

// RunInput is everything the agent loop needs for a single turn.
// Required fields (Slack through UserText) identify the conversation;
// optional fields configure one run's observer hooks, system-prompt
// additions, and job-context metadata. Pointer-to-struct isn't used
// because every callsite has all the required fields on hand.
type RunInput struct {
	// Slack client, tenant/user/session, and the three conversation
	// coordinates are required for every run.
	Slack    *kitslack.Client
	Tenant   *models.Tenant
	User     *models.User
	Session  *models.Session
	Channel  string
	ThreadTS string
	UserText string

	// TypedText is exactly what a person typed to start this run, with
	// nothing added by code. The web addresses in it are ones Kit may open
	// for them (tools.FetchGate). Set only where a person is talking to Kit.
	TypedText string

	// MessageTS is the Slack message that started this run, when there is
	// one. Tools that record where work was asked for read it.
	MessageTS string

	// Job, when non-nil, marks this run as a scheduled-job execution
	// and adds author metadata to the system prompt. Slack-live and chat
	// runs leave it nil.
	Job *JobContext

	// Responder overrides where reply_in_thread sends its output. When
	// nil the handler defaults to a Slack responder.
	Responder tools.Responder

	// OnToolCall, OnIteration are no-op if nil. The chat path wires them
	// to emit SSE status/tool events to the browser.
	OnToolCall  func(name string)
	OnIteration func()

	// OnUsage, when set, receives each LLM response's token usage with the
	// model it ran on, so a surface can tally and show what a turn cost.
	OnUsage func(model string, u anthropic.Usage)

	// MaxIterations caps LLM round trips for this run; 0 means the
	// default. Scoped chats that render and look at images (poster chat)
	// raise it, since every look is a round trip.
	MaxIterations int

	// SystemSuffix is appended to the system prompt for this run only.
	// Chat uses it to inject the card the user is acting on, so the
	// prompt-shaped context doesn't accumulate in replayed history when
	// the user sends follow-up messages on the same card.
	SystemSuffix string

	// HistoryWindow, when > 0, caps replayed message_received +
	// assistant_turn pairs from session history at the last N, and
	// drops tool_results blocks entirely from replay. Used by the
	// card-chat path (HistoryWindow=6) to keep per-card conversations
	// bounded; Slack and job runs leave it 0 (full replay, today's
	// behavior).
	HistoryWindow int

	// DropGatedTools, when true, removes PolicyGate tools from the
	// registry before this run. Used by the card-chat revision path as
	// defense-in-depth against prompt injection in card content that
	// might try to coerce the LLM into calling a gated tool directly.
	// The registry-level gate would still catch such calls, but a
	// HALTED result mid-chat is confusing UX.
	DropGatedTools bool

	// Model is the Anthropic Messages API model ID to run this turn
	// under (e.g. anthropic.ModelSonnet()). Empty → Haiku. Job callers
	// resolve job.Model (a tier name) through models.JobModelID before
	// passing the result here.
	Model string

	// WidgetAllowedTools, when non-empty, restricts the registry to
	// exactly the named tools. Set by the website chat widget to clamp
	// the agent to a read-only Q&A surface (skills, memories, calendar,
	// terminal reply). Distinct from JobPolicy.AllowedTools — no
	// infrastructure carve-out is applied, and it is enforced via
	// Registry.RestrictToTools so both DefinitionsFor and
	// ExecuteWithResult see the same set.
	WidgetAllowedTools []string

	// WidgetMode, when true, builds the system prompt via
	// BuildWidgetSystemPrompt instead of the standard assembly. Used
	// alongside WidgetAllowedTools for anonymous website conversations
	// where User is nil and the prompt must not mention Slack.
	WidgetMode bool

	// Device, when set, runs the turn as a paired device (the bar iPad):
	// User is nil, the caller is the device with its assigned roles, and
	// the system prompt is the staff-device one. Pair with
	// WidgetAllowedTools to keep it to read-only answers.
	Device *models.Actor

	// WidgetTenantName overrides the tenant name used by the widget
	// system prompt. Falls back to Tenant.Name when empty.
	WidgetTenantName string

	// Attachments are files the user attached to THIS turn. Their bytes are
	// NOT placed in context — a cheap manifest (id/filename/mime/size) is
	// appended to the user message so the model can fetch any of them via
	// the read_attachment tool on demand. The manifest persists in history,
	// so follow-up turns can still reference and re-read them.
	Attachments []AttachmentRef

	// TerminalOnly, when non-empty, replaces Def.Terminal for this run: only
	// a successful call to one of these tools ends the loop. Named-agent
	// runs set it to their finish tool, so a Slack post is a step in the
	// work rather than the end of it.
	TerminalOnly []string

	// StopOnHalt ends the loop as soon as a tool call is intercepted into
	// an approval card, instead of giving the model one more turn to tell
	// the user it is queued. Named-agent runs wait for the approval and
	// resume in the same session.
	StopOnHalt bool

	// ThreadReply registers reply_in_thread even though the session is
	// bot-initiated, bound to Channel and ThreadTS. Named-agent runs use it
	// to answer in the thread the work was asked in.
	ThreadReply bool

	// OnlyTools, when non-empty, narrows the registry to exactly these
	// tools and sends every one of them up front (no tool search). For runs
	// with a short, fixed tool list.
	OnlyTools []string

	// LimitPrompt, when set, is put to the model in one extra tool-less
	// call if the run uses up its iterations without finishing; the reply
	// comes back as RunResult.LimitSummary.
	LimitPrompt string
}

// RunResult says how a run ended, for callers that act on it. Slack and
// chat callers ignore it and use Run.
type RunResult struct {
	// Terminal is true when a terminal tool ended the loop.
	Terminal bool
	// Halted is true when the loop stopped on an approval card (StopOnHalt).
	Halted bool
	// HitLimit is true when the loop used every iteration without ending.
	HitLimit bool
	// FinalText is the model's closing text when it ended its turn without
	// a tool call.
	FinalText string
	// LimitSummary is the model's answer to LimitPrompt after HitLimit.
	LimitSummary string
}

// Run executes the agent loop for a user message.
func (a *Agent) Run(ctx context.Context, in RunInput) error {
	_, err := a.RunWithResult(ctx, in)
	return err
}

// RunWithResult is Run for callers that need to know how the loop ended.
func (a *Agent) RunWithResult(ctx context.Context, in RunInput) (RunResult, error) {
	// Every run is one tenant's work: its model calls, and those of the
	// tools it runs, go out on that tenant's Anthropic key if it has one.
	ctx = llmkeys.StampTenant(ctx, in.Tenant.ID)
	start := time.Now()
	if in.Job == nil {
		// Someone is waiting on this run (a Slack message, a console or
		// card chat). A rate-limited model call may retry for a few
		// seconds, not for minutes: past that, say so. Jobs and agent
		// runs keep the client's longer limits.
		ctx = anthropic.WithRetryBudget(ctx, anthropic.InteractiveRetryBudget)
	}
	st := a.prepareRun(ctx, &in)
	if st.status != nil {
		defer st.status.cleanup(ctx)
	}

	limit := in.MaxIterations
	if limit <= 0 {
		limit = maxIterations
	}
	stopped := false
	for i := range limit {
		stop, err := a.step(ctx, in, st, i)
		if err != nil {
			if (anthropic.IsRateLimit(err) || anthropic.IsCoolingDown(err)) && !in.Session.BotInitiated {
				a.sendLimitNotice(ctx, st.ec, in, err)
				return st.result, nil
			}
			var rejected *anthropic.KeyRejectedError
			if errors.As(err, &rejected) && !in.Session.BotInitiated {
				// Somebody is waiting on a reply the model can't write.
				// Tell them why, then still fail the run.
				a.sendKeyRejectedNotice(ctx, st.ec, in, rejected)
			}
			return st.result, err
		}
		if stop {
			stopped = true
			break
		}
	}
	if !stopped {
		st.result.HitLimit = true
		if in.LimitPrompt != "" {
			st.result.LimitSummary = a.limitSummary(ctx, in, st, limit)
		}
	}

	if !st.sentMessage && !in.Session.BotInitiated {
		a.sendFallback(ctx, st.ec, in)
	}

	_ = models.AppendSessionEvent(ctx, a.pool, in.Tenant.ID, in.Session.ID, models.EventTypeSessionComplete, map[string]any{
		"duration_ms":      time.Since(start).Milliseconds(),
		"total_input":      st.usage.in,
		"total_output":     st.usage.out,
		"total_cache_read": st.usage.cacheRead,
	})

	return st.result, nil
}
