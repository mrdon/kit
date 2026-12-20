package agenthooks

import (
	"context"
	"sort"
	"sync"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/services"
)

// Builtin describes an agent Kit knows how to set up in one step: its
// charter, model and grants come from the app that gives it work, so an
// admin does not have to write them. Creating one does not turn on the
// work it is for; NextStep says how to do that.
type Builtin struct {
	// Kind is what an admin asks for it by, e.g. "copywriter".
	Kind string
	// Name is the agent's default display name.
	Name string
	// Summary is one line shown when listing the kinds.
	Summary string
	// Charter is the agent's standing instruction.
	Charter string
	// Model is a model ref, e.g. "anthropic:sonnet".
	Model string
	// Tools are granted at creation. Each must be grantable.
	Tools []string
	// MaxTurnsPerRun, when set, replaces the default turn limit: for a
	// built-in whose run is handed a batch that must fit in one run.
	MaxTurnsPerRun int
	// NeedsRole is true when the agent must be given at least one role to
	// be useful (it works tasks owned by a team).
	NeedsRole bool
	// NextStep tells the admin how to turn its work on. %s-free prose;
	// the agent's name is substituted for the literal "{agent}".
	NextStep string

	// The three below let the console show whether the agent's work is
	// on and switch it, without the admin typing the NextStep. All
	// optional.

	// Status reports whether this workspace has the work turned on for
	// the given agent, and what the path it replaces is doing.
	Status func(ctx context.Context, tenantID, agentUserID uuid.UUID) (BuiltinStatus, error)
	// Switch turns the work on or off. It is the owning app's own tool
	// logic, and makes that tool's permission checks itself.
	Switch func(ctx context.Context, c *services.Caller, sw BuiltinSwitch) (string, error)
	// Schedule, for a built-in whose work is a schedule rather than a
	// setting of its app: the agents app turns it on by making this
	// schedule and off by pausing it.
	Schedule *BuiltinSchedule
}

// BuiltinStatus is whether a built-in's work is on.
type BuiltinStatus struct {
	On bool
	// Detail says what is happening, in a sentence.
	Detail string
	// Legacy says what the path this agent replaces is doing right now
	// (Kit's own email intake, say). Empty when there is none.
	Legacy string
}

// BuiltinSwitch is a request to turn a built-in's work on or off.
type BuiltinSwitch struct {
	AgentUserID uuid.UUID
	AgentName   string
	On          bool
	// Role is the role the work is for, when the built-in needs one.
	Role string
}

// BuiltinSchedule is the schedule that turns a built-in's work on.
type BuiltinSchedule struct {
	Name         string
	Subjects     string
	CronExpr     string
	Instructions string
}

var (
	builtinMu sync.RWMutex
	builtins  = map[string]Builtin{}
)

// RegisterBuiltin adds (or replaces) a built-in agent kind.
func RegisterBuiltin(b Builtin) {
	builtinMu.Lock()
	defer builtinMu.Unlock()
	builtins[b.Kind] = b
}

// BuiltinByKind finds a registered kind.
func BuiltinByKind(kind string) (Builtin, bool) {
	builtinMu.RLock()
	defer builtinMu.RUnlock()
	b, ok := builtins[kind]
	return b, ok
}

// Builtins lists the registered kinds by name.
func Builtins() []Builtin {
	builtinMu.RLock()
	defer builtinMu.RUnlock()
	out := make([]Builtin, 0, len(builtins))
	for _, b := range builtins {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}
