package services

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mrdon/kit/internal/scripts"
)

// The text of the confirmation card behind every script job; see
// scripts_jobtool.go for when one is filed and how it is checked.

// scriptLine names a script and the version a job would run today.
func (s *ScriptService) scriptLine(ctx context.Context, c *Caller, t *target, r *runnable) string {
	if t.Builtin != nil {
		return fmt.Sprintf("`%s`, built into Kit (content hash `%s`)", t.Builtin.Name, ShortID(r.sha))
	}
	label := scripts.OneLine(s.ScopeLabel(ctx, c.TenantID, t.Script.Scope), 80)
	return fmt.Sprintf("`%s` (%s), approved version %d (content hash `%s`). Each run uses whichever version is approved at the time",
		t.Script.Name, label, r.number, ShortID(r.sha))
}

// jobCard is everything a confirmation card says.
type jobCard struct {
	lead   string
	script string
	args   map[string]any
	when   string
	output ScriptOutput
	// owner names the one person the card is for, with their id: a card
	// answered by anyone else does not read the same and is refused.
	owner string
}

func (s *ScriptService) ownerLabel(ctx context.Context, c *Caller) string {
	return fmt.Sprintf("%s, user %s", s.person(ctx, c.TenantID, &c.UserID).name, ShortID(c.UserID.String()))
}

func (j jobCard) body(via string) string {
	var b strings.Builder
	b.WriteString(askedBy(j.owner, via) + "\n\n")
	fmt.Fprintf(&b, "%s. From then on it runs by itself, with no person and no model checking each run, as %q and with their permissions.\n\n", j.lead, j.owner)
	fmt.Fprintf(&b, "**Script:** %s.\n", j.script)
	args := j.args
	if args == nil {
		args = map[string]any{}
	}
	enc, _ := json.MarshalIndent(args, "", "  ")
	shown, err := scripts.Exact("script_args", string(enc))
	if err != nil {
		shown = "(could not be shown: " + scripts.OneLine(err.Error(), 200) + ")"
	}
	fmt.Fprintf(&b, "**Arguments** (kept files they name are read as %q on every run):\n%s\n", j.owner, shown)
	fmt.Fprintf(&b, "**When:** %s.\n", j.when)
	fmt.Fprintf(&b, "**Where each run's output goes:** %s.\n", outputWords(j.output))
	return b.String()
}

// outputWords says exactly where a job's output is delivered.
func outputWords(out ScriptOutput) string {
	switch out.To {
	case OutputCard:
		if out.Role != "" {
			return fmt.Sprintf("a decision card titled %q, for everyone in role %q", out.Title, out.Role)
		}
		return fmt.Sprintf("a decision card titled %q, for you alone", out.Title)
	case OutputSlack:
		if out.ChannelID == "" {
			return fmt.Sprintf("a Slack DM to you, headed %q", out.Title)
		}
		return fmt.Sprintf("a post in Slack channel `%s`, headed %q", out.ChannelID, out.Title)
	case OutputTask:
		if out.Role != "" {
			return fmt.Sprintf("a new task titled %q in role %q", out.Title, out.Role)
		}
		return fmt.Sprintf("a new task titled %q in your primary role", out.Title)
	case OutputMemory:
		scope := out.Scope
		if scope == "" {
			scope = "user"
		}
		where := map[string]string{"user": "your own memories", "tenant": "the memories of the whole workspace, read into everyone's context"}[scope]
		if where == "" {
			where = fmt.Sprintf("the memories of role %q", scope)
		}
		if out.Key != "" {
			return fmt.Sprintf("%s, under key %q (each run replaces the last)", where, out.Key)
		}
		return where + ", one new memory a run"
	}
	return "nowhere Kit knows"
}
