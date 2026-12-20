package agents

// run_subagent: a named agent's run hands a bounded piece of work to a
// fresh-context helper loop and gets its final text back
// (docs/agent-tasks-and-subagents.md, section 5).
//
// It exists only inside an agent run, like the workspace tools, so it has
// no MCP counterpart: a harness on MCP is not a run, has no sandbox to
// share and no budget to charge, and has subagents of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	kitslack "github.com/mrdon/kit/internal/slack"
	"github.com/mrdon/kit/internal/tools"
)

// subagentTools is the metadata for run_subagent. Its effect is internal:
// the subagent can only read, work in the run's own sandbox, run scripts
// and load skills, and what it costs is charged to the run. It is granted
// per agent like any other tool.
var subagentTools = []services.ToolMeta{{
	Name:   toolRunSubagent,
	Effect: services.EffectInternal,
	Description: "Hand a bounded piece of work to a subagent: a fresh helper that sees only what you give it " +
		"(instructions plus input), works in your sandbox, and returns its final answer as text. " +
		"Files it writes in the workspace are yours, and kept files sync back as usual. " +
		"Use it to keep bulky reading or a second opinion out of your own context, for example summarising a long file or checking a draft against a rubric. " +
		"You wait while it runs. A subagent can only read, use the sandbox, run scripts and load skills: it cannot change Kit state outside the workspace or send anything out, and cannot call run_subagent. " +
		"Pass tools it may use (a subset of yours, from those kinds). model, if given, must be as cheap as yours or cheaper (e.g. anthropic:haiku). " +
		"Its cost counts against your run's budget. " +
		"Or pass preset to use one a skill ships (skill name and preset name) instead of instructions, tools, model and max_turns. " +
		"Agent runs only: there is no MCP version of this tool.",
	Schema: services.Props(map[string]any{
		"instructions": services.Field("string", "What the subagent is to do and how to answer. It sees nothing else of yours."),
		"input":        services.Field("string", "The material to work on: it goes in the subagent's first message. Large data belongs in a file in your sandbox; name the path here."),
		"tools": map[string]any{
			"type": "array", "items": map[string]any{"type": "string"},
			"description": "Tools the subagent may use: read tools, bash, read_file, write_file, edit_file, glob, run_script, load_skill, load_skill_file, that you also hold.",
		},
		"model":     services.Field("string", "Optional model, provider:model or a tier (anthropic:haiku). Default: yours. Never dearer than yours."),
		"max_turns": services.Field("integer", "Optional cap on its model round trips: default 10, at most 30."),
		"preset": services.Props(map[string]any{
			"skill": services.Field("string", "Name of the skill that ships the preset."),
			"name":  services.Field("string", "The preset's name in that skill."),
		}),
	}),
}}

// subagentEnv is what a run's run_subagent calls need from the run
// itself. execute puts one on the context of every stretch.
type subagentEnv struct {
	loop    *agent.Agent
	tenant  *models.Tenant
	user    *models.User
	session *models.Session
	job     *agent.JobContext
	// tools are the run's own grants: a subagent gets a subset.
	tools []string
	// model is the ID the run is on: the ceiling for a subagent's.
	model string
	spend *runSpend
	// slack and where the run is replying: a subagent's read tools look at
	// Slack with the parent's client.
	slack             *kitslack.Client
	channel, threadTS string
}

type subagentEnvKey struct{}

func withSubagentEnv(ctx context.Context, e *subagentEnv) context.Context {
	return context.WithValue(ctx, subagentEnvKey{}, e)
}

// registerSubagentTool puts run_subagent on the registry of a named
// agent's run. Nobody else gets it.
func registerSubagentTool(r *tools.Registry, caller *services.Caller) {
	if caller == nil || !caller.AgentUser {
		return
	}
	for _, meta := range subagentTools {
		r.Register(tools.Def{
			Name: meta.Name, Description: meta.Description, Schema: meta.Schema,
			// Not something a person approves: it is the run's own helper,
			// and a call re-run from an approval card would have no run.
			DenyCallerGate: true,
			Handler:        runSubagentHandler,
		})
	}
}

// subagentCall is a run_subagent call after its arguments are checked.
type subagentCall struct {
	instructions string
	input        string
	tools        []string
	model        string
	maxTurns     int
	preset       string // "skill/name", or "" for a free-form call
}

func runSubagentHandler(ec *tools.ExecContext, input json.RawMessage) (string, error) {
	env, _ := ec.Ctx.Value(subagentEnvKey{}).(*subagentEnv)
	if env == nil {
		return "", errors.New("run_subagent only works inside an agent's run")
	}
	args := toolArgs{}
	if err := json.Unmarshal(input, &args); err != nil {
		return "", fmt.Errorf("parsing input: %w", err)
	}
	call, err := env.resolve(ec, args)
	if err != nil {
		return "", err
	}
	// The parent is refused once its budget is spent, before any work.
	if err := env.spend.check(ec.Ctx); err != nil {
		return "", err
	}
	return env.run(ec, call)
}

// resolve turns a call's arguments, free-form or from a preset, into a
// subagentCall that obeys the rules whichever way it was asked for.
func (e *subagentEnv) resolve(ec *tools.ExecContext, args toolArgs) (*subagentCall, error) {
	c := &subagentCall{input: args.str("input")}
	if c.input == "" {
		return nil, errors.New("input is required: it is the subagent's first message")
	}
	turns := args.intOr("max_turns", 0)
	tools, _ := args.strings("tools")
	if p, ok := args["preset"].(map[string]any); ok {
		if args.str("instructions") != "" || len(tools) > 0 || args.str("model") != "" || turns != 0 {
			return nil, errors.New("with preset, pass only preset and input: the preset fixes instructions, tools, model and max_turns")
		}
		preset, err := e.loadPreset(ec, toolArgs(p))
		if err != nil {
			return nil, err
		}
		c.instructions, tools, c.model, turns = preset.Instructions, preset.Tools, preset.Model, preset.MaxTurns
		c.preset = preset.Skill + "/" + toolArgs(p).str("name")
	} else {
		c.instructions = args.str("instructions")
		c.model = args.str("model")
		if c.instructions == "" {
			return nil, errors.New("instructions is required (or pass preset)")
		}
	}
	var err error
	if c.tools, err = checkSubagentTools(tools, e.tools); err != nil {
		return nil, err
	}
	if c.model, err = resolveSubagentModel(c.model, e.model); err != nil {
		return nil, err
	}
	if c.maxTurns, err = checkSubagentTurns(turns); err != nil {
		return nil, err
	}
	return c, nil
}

// loadPreset reads the preset a call names from its skill, as the run's
// agent, so a skill the agent cannot see has no presets for it.
func (e *subagentEnv) loadPreset(ec *tools.ExecContext, p toolArgs) (*resolvedPreset, error) {
	skill, name := p.str("skill"), p.str("name")
	if skill == "" || name == "" {
		return nil, errors.New("preset needs both skill (the skill's name) and name (the preset's name)")
	}
	sk, files, err := ec.Svc.Skills.ResolveByName(ec.Ctx, ec.Caller(), skill)
	if err != nil || sk == nil {
		return nil, fmt.Errorf("no skill %q you can use", skill)
	}
	return presetFromSkill(sk, files, name)
}

// run does the call: it writes the subagent's system prompt, runs the
// loop, and turns how it ended into the tool's result.
func (e *subagentEnv) run(ec *tools.ExecContext, c *subagentCall) (string, error) {
	// What the call cost is written to the run when the call ends, however
	// it ends, so a crash later in the stretch cannot lose it.
	defer e.spend.flush(ec.Ctx)
	res, err := e.loop.RunSubagent(ec.Ctx, agent.SubagentInput{
		Tenant: e.tenant, User: e.user, Session: e.session, Job: e.job,
		Slack: e.slack, Channel: e.channel, ThreadTS: e.threadTS,
		CallID: uuid.NewString(), Model: c.model, Preset: c.preset,
		System:       mustRender("system_subagent.tmpl", map[string]any{"Instructions": c.instructions}),
		Instructions: c.instructions, Input: c.input, Tools: c.tools, MaxTurns: c.maxTurns,
		OnUsage:    e.spend.charge,
		BeforeTurn: e.spend.check,
	})
	switch {
	case err != nil:
		return "", fmt.Errorf("the subagent stopped: %w", err)
	case res.HitLimit:
		said := res.Text
		if said == "" {
			said = "(it had said nothing)"
		}
		return fmt.Sprintf("The subagent used all %d of its turns without finishing. The last thing it said:\n%s", c.maxTurns, said), nil
	case strings.TrimSpace(res.Text) == "":
		return "The subagent finished without saying anything.", nil
	}
	return res.Text, nil
}
