package agenthooks

import (
	"sort"
	"sync"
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
	// NeedsRole is true when the agent must be given at least one role to
	// be useful (it works tasks owned by a team).
	NeedsRole bool
	// NextStep tells the admin how to turn its work on. %s-free prose;
	// the agent's name is substituted for the literal "{agent}".
	NextStep string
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
