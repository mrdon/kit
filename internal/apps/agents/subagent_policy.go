package agents

// What a subagent may be given (docs/agent-tasks-and-subagents.md,
// section 5). The rule is an allowlist decided here, in code: a tool is
// allowed only if it is classified as one of the kinds below, so a tool
// nobody has classified, or one added later, is refused until someone
// decides it belongs.

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/services"
)

const (
	toolRunSubagent = "run_subagent"

	subagentDefaultTurns = 10
	subagentMaxTurns     = 30
)

// subagentSandboxTools are allowed because they act only inside the run's
// own sandbox (or, for the skill tools, only read): the workspace tools,
// the library-script runner and the two skill readers.
var subagentSandboxTools = map[string]bool{
	toolBash: true, toolReadFile: true, toolWriteFile: true, toolEditFile: true, toolGlob: true,
	"run_script": true, "load_skill": true, "load_skill_file": true,
}

// subagentToolKind says why a tool may go to a subagent, or "" when it
// may not. Read tools are those classified services.EffectRead; anything
// that changes Kit state or leaves Kit is some other effect, and a tool
// with no effect at all is unclassified. run_subagent itself is never
// allowed: a subagent is one level deep.
func subagentToolKind(name string) string {
	if name == toolRunSubagent {
		return ""
	}
	if subagentSandboxTools[name] {
		return "sandbox"
	}
	if effect, ok := ToolEffect(name); ok && effect == services.EffectRead {
		return "read"
	}
	return ""
}

// subagentAllowedFrom lists, sorted, the tools of a parent's grants that a
// subagent could be given.
func subagentAllowedFrom(parent []string) []string {
	var out []string
	for _, n := range parent {
		if subagentToolKind(n) != "" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// checkSubagentTools validates a requested tool list against the parent's
// grants. It returns the list, de-duplicated and sorted, or an error that
// names what is allowed.
func checkSubagentTools(requested, parent []string) ([]string, error) {
	if len(requested) == 0 {
		return nil, fmt.Errorf("tools is empty: name the tools the subagent may use. %s", allowedHint(parent))
	}
	var refused []string
	for _, n := range requested {
		switch {
		case subagentToolKind(n) == "" && slices.Contains(parent, n):
			refused = append(refused, n+" (a subagent may only read, use the sandbox, run scripts and load skills: it cannot change Kit or send anything out, and cannot call run_subagent)")
		case subagentToolKind(n) == "":
			refused = append(refused, n+" (not a tool a subagent can have)")
		case !slices.Contains(parent, n):
			refused = append(refused, n+" (you do not hold it, so you cannot pass it on)")
		}
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("these tools are not allowed for a subagent: %s. %s", strings.Join(refused, "; "), allowedHint(parent))
	}
	out := slices.Clone(requested)
	sort.Strings(out)
	return slices.Compact(out), nil
}

func allowedHint(parent []string) string {
	allowed := subagentAllowedFrom(parent)
	if len(allowed) == 0 {
		return "You hold no tool a subagent may use."
	}
	return "Tools you can pass: " + strings.Join(allowed, ", ") + "."
}

// resolveSubagentModel picks the subagent's model: the parent's unless one
// is named, and never dearer than the parent's. requested is a tier name,
// "provider:model" or a literal model ID, as for an agent's own model.
func resolveSubagentModel(requested, parentModelID string) (string, error) {
	if strings.TrimSpace(requested) == "" {
		return parentModelID, nil
	}
	ref, err := ParseModelRef(requested)
	if err != nil {
		return "", err
	}
	id := ref.ModelID()
	if anthropic.RelativePrice(id) > anthropic.RelativePrice(parentModelID) {
		return "", fmt.Errorf("model %q costs more than yours (%s): a subagent must run on the same model or a cheaper one, such as anthropic:haiku", requested, parentModelID)
	}
	return id, nil
}

// checkSubagentTurns validates a turn cap; 0 means the default.
func checkSubagentTurns(n int) (int, error) {
	switch {
	case n == 0:
		return subagentDefaultTurns, nil
	case n < 0 || n > subagentMaxTurns:
		return 0, fmt.Errorf("max_turns must be between 1 and %d (default %d)", subagentMaxTurns, subagentDefaultTurns)
	}
	return n, nil
}
