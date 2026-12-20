// Package agents is the named-agent app: AI teammates that are users of
// the tenant (users.is_agent) with a charter, roles and granted tools, and
// that work tasks assigned to them. See docs/agent-swarm.md.
//
// Nothing here is a second way to run a model or to enforce a tool
// policy. A run is a jobs row in the scheduler's agent lane, executed by
// internal/agent's loop, with the agent's grants compiled into the same
// models.Policy that scheduled jobs use.
package agents

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/agents/schedkind"
	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/auth"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/scheduler"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// AgentsApp wires named agents into Kit.
type AgentsApp struct {
	pool *pgxpool.Pool
	svc  *AgentService
	// agent is the shared agent loop; slackFor builds the client a run
	// posts with. Both are set by Configure. Until then a claimed run
	// fails with a clear error rather than a nil dereference.
	agent    *agent.Agent
	slackFor SlackFactory
	// enc opens the tenant's own Anthropic key, if it has one, so a run
	// can use it and record that it did.
	enc *crypto.Encryptor
	// signer authenticates the console API; baseURL is Kit's own address,
	// for links in cards. Both set by Configure.
	signer  *auth.SessionSigner
	baseURL string
}

var instance *AgentsApp

func init() {
	instance = &AgentsApp{}
	apps.Register(instance)
	tools.SetWorkspaceSaver(instance.saveToWorkspace)
	tools.SetWorkspaceReader(instance.readWorkspaceFile)
}

// Configure hands the app what a run needs: the agent loop, the encryptor
// that opens tenant bot tokens, and the scheduler to kick when a run is
// queued. Called once at startup after the scheduler exists.
func Configure(ag *agent.Agent, enc *crypto.Encryptor, kicker Kicker, signer *auth.SessionSigner, baseURL string) {
	if instance == nil || instance.svc == nil {
		return
	}
	instance.signer = signer
	instance.baseURL = baseURL
	instance.agent = ag
	instance.enc = enc
	instance.svc.kicker = kicker
	instance.slackFor = func(_ context.Context, tenant *models.Tenant) (*kitslack.Client, error) {
		if enc == nil {
			return nil, errors.New("no encryptor configured")
		}
		token, err := enc.Decrypt(tenant.BotToken)
		if err != nil {
			return nil, errors.New("decrypting bot token")
		}
		return kitslack.NewClient(token), nil
	}
}

// Service returns the app's AgentService, or nil before Init.
func Service() *AgentService {
	if instance == nil {
		return nil
	}
	return instance.svc
}

// Init builds the service and plugs the app into the task app's wake
// hooks and the scheduler.
func (a *AgentsApp) Init(pool *pgxpool.Pool) {
	a.pool = pool
	a.svc = NewService(pool)
	a.svc.slack = func(ctx context.Context, tenant *models.Tenant) (*kitslack.Client, error) {
		if a.slackFor == nil {
			return nil, errors.New("agents app is not configured")
		}
		return a.slackFor(ctx, tenant)
	}
	task.OnAgentWork = task.AgentWorkHooks{
		CheckAssign: a.svc.checkAssign,
		Notify:      a.svc.onTaskEvent,
		CheckCode:   a.svc.checkCodeTrigger,
		CodeWake:    a.svc.codeWake,
	}
	services.AgentRequesterCheck = a.svc.checkRequesterAdmin
	delegations.OnRevoked = onDelegationRevoked
	cards.SetAgentAnswerHook(a.svc.onCardAnswered)
	agenthooks.SetTaskOfJob(a.svc.taskOfJob)
	services.OnAgentRolesChanged = a.svc.onRolesChanged
	scheduler.RegisterJobRunner(&runner{app: a})
	scheduler.RegisterJobRunner(&scheduleRunner{app: a})
	if err := schedkind.Register(); err != nil && !errors.Is(err, agenthooks.ErrKindRegistered) {
		slog.Error("registering the schedule trigger", "error", err)
	}
	onRunEnded = a.svc.settleRun
	a.registerTriggerKinds()
	a.registerSchedule()
	a.registerDigest()
}

func (a *AgentsApp) Name() string { return "agents" }

// SystemPrompt is empty: admins find the tools by their descriptions, and
// an agent's own instructions come from its run prompt.
func (a *AgentsApp) SystemPrompt() string { return "" }

func (a *AgentsApp) ToolMetas() []services.ToolMeta { return agentTools }

func (a *AgentsApp) RegisterAgentTools(ctx context.Context, registerer any, caller *services.Caller, isAdmin bool) {
	r, ok := registerer.(*tools.Registry)
	if !ok || a.svc == nil {
		return
	}
	registerAgentTools(ctx, r, caller, isAdmin, a.svc)
	registerWorkspaceTools(r, caller, a.svc)
	registerSubagentTool(r, caller)
}

func (a *AgentsApp) RegisterMCPTools(_ *pgxpool.Pool, _ *services.Services) []mcpserver.ServerTool {
	if a.svc == nil {
		return nil
	}
	return buildMCPTools(a.svc)
}
