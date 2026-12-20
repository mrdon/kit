package agents

// Handing work to an agent (docs/agent-swarm.md, section 5): who a person
// may hand work to, and the handoff tool that turns a request into one
// task per deliverable, assigned to the agent.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/task"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
	toolHandoff = "handoff"
	// maxHandoffTasks bounds one handoff: each task is a run that costs
	// money, and a model that splits a request into dozens has misread it.
	maxHandoffTasks = 10
	// rosterLineMax is how much of a charter the roster shows.
	rosterLineMax = 140
)

// usableAgent is an agent a caller may give work to, with the roles it
// was explicitly given.
type usableAgent struct {
	Agent
	RoleIDs   []uuid.UUID
	RoleNames []string
}

// usableAgents returns the enabled agents c may give work to: all of them
// for an admin, otherwise those sharing one of c's roles. It is the rule
// the assign hook enforces (checkAssign), asked ahead of time. The
// implicit member role doesn't count: nobody decided that about an agent.
func (s *AgentService) usableAgents(ctx context.Context, c *services.Caller) ([]usableAgent, error) {
	if c == nil || c.TenantID == uuid.Nil {
		return nil, nil
	}
	if c.IsAdmin {
		return listUsableAgents(ctx, s.pool, c.TenantID, nil)
	}
	if len(c.RoleIDs) == 0 {
		return nil, nil
	}
	return listUsableAgents(ctx, s.pool, c.TenantID, c.RoleIDs)
}

// Roster returns the agents c may hand work to, as name and a one-line
// description. It is what a non-admin's list_agents shows and what the
// handoff tool's description lists; it never carries a charter in full, a
// tool list or a limit.
func (s *AgentService) Roster(ctx context.Context, c *services.Caller) ([]services.AgentRosterEntry, error) {
	usable, err := s.usableAgents(ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]services.AgentRosterEntry, 0, len(usable))
	for _, a := range usable {
		out = append(out, services.AgentRosterEntry{Name: a.Name, About: charterLine(a.Description)})
	}
	return out, nil
}

// charterLine is the one line of a charter shown to people who may use
// the agent: its first line, cut short. The rest is the admin's
// instructions to the agent and stays with admins.
func charterLine(charter string) string {
	for line := range strings.SplitSeq(charter, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return oneLine(line, rosterLineMax)
		}
	}
	return ""
}

// HandoffTask is one deliverable.
type HandoffTask struct {
	Title       string
	Description string
	Priority    string
	DueDate     *time.Time
}

// HandoffInput is what the handoff tool takes.
type HandoffInput struct {
	Agent    string
	Tasks    []HandoffTask
	RoleName string
	// Origin is the Slack thread and message the request was made in, if
	// it was made in Slack: where the agent replies and reacts.
	Origin slackOrigin
}

// slackOrigin is where in Slack a request was made.
type slackOrigin struct {
	Channel   string
	ThreadTS  string
	MessageTS string
}

// HandoffResult is what a handoff did.
type HandoffResult struct {
	Agent string
	Role  string
	Tasks []*task.Task
	// InThread is true when the agent will reply in the Slack thread the
	// request was made in.
	InThread bool
}

// Handoff gives an agent work: one task per deliverable, in a role the
// agent works in, assigned to it. Assigning is what wakes the agent, so
// each task becomes its own run and several run side by side.
//
// The caller needs no more than they would to create and assign the tasks
// by hand: the task service checks the role and the assign hook checks
// the agent.
func (s *AgentService) Handoff(ctx context.Context, c *services.Caller, in HandoffInput) (*HandoffResult, error) {
	if c == nil || c.AgentUser {
		return nil, errors.New("handoff is for people; an agent hands a task on with finish_task_run (outcome reassign)")
	}
	a, err := s.handoffTarget(ctx, c, in.Agent)
	if err != nil {
		return nil, err
	}
	if len(in.Tasks) == 0 {
		return nil, errors.New("tasks is required: one task per deliverable")
	}
	if len(in.Tasks) > maxHandoffTasks {
		return nil, fmt.Errorf("at most %d tasks in one handoff; ask the person to narrow it down", maxHandoffTasks)
	}
	// Everything that can be checked is checked before anything is
	// created: a handoff refused half way leaves tasks already running.
	for i, t := range in.Tasks {
		if strings.TrimSpace(t.Title) == "" {
			return nil, fmt.Errorf("task %d needs a title", i+1)
		}
		if t.Priority != "" && !task.ValidPriority(t.Priority) {
			return nil, fmt.Errorf("task %d: priority %q is not one of %s", i+1, t.Priority, strings.Join(task.Priorities, ", "))
		}
	}
	role, err := handoffRole(c, a, in.RoleName)
	if err != nil {
		return nil, err
	}
	res := &HandoffResult{Agent: a.Name, Role: role, InThread: in.Origin.Channel != "" && in.Origin.ThreadTS != ""}
	for _, ht := range in.Tasks {
		t, err := createTask(ctx, c, task.CreateInput{
			Title: strings.TrimSpace(ht.Title), Description: strings.TrimSpace(ht.Description),
			Priority: ht.Priority, DueDate: ht.DueDate, RoleName: role, AssigneeUserID: &a.UserID,
			OriginSlackChannel: in.Origin.Channel, OriginSlackThreadTS: in.Origin.ThreadTS,
			OriginSlackMessageTS: in.Origin.MessageTS,
		})
		if err != nil {
			return res, partialHandoff(res, len(in.Tasks), handoffTaskError(err, role))
		}
		res.Tasks = append(res.Tasks, t)
	}
	return res, nil
}

// createTask creates one handed-over task. A variable so a test can make
// one fail part way through a handoff.
var createTask = func(ctx context.Context, c *services.Caller, in task.CreateInput) (*task.Task, error) {
	return task.Service().Create(ctx, c, in)
}

// partialHandoff is the error for a handoff that stopped part way. It
// names the tasks that were created, which are already being worked, so
// whoever retries hands over only the rest.
func partialHandoff(res *HandoffResult, asked int, cause error) error {
	if len(res.Tasks) == 0 {
		return cause
	}
	var made []string
	for _, t := range res.Tasks {
		made = append(made, fmt.Sprintf("[%s] %s", t.ID, t.Title))
	}
	return fmt.Errorf("%w. %d of %d tasks were already created and %s is working them: %s. Do not hand those over again; retry only the rest",
		cause, len(res.Tasks), asked, res.Agent, strings.Join(made, "; "))
}

// handoffTarget resolves the agent a caller named, among those they may
// use. A message addressed to one agent by name (Direct) can only be
// handed to that agent.
func (s *AgentService) handoffTarget(ctx context.Context, c *services.Caller, ref string) (*usableAgent, error) {
	usable, err := s.usableAgents(ctx, c)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	var found *usableAgent
	for i := range usable {
		if strings.EqualFold(usable[i].Name, ref) || usable[i].UserID.String() == ref {
			found = &usable[i]
		}
	}
	if found == nil {
		names := make([]string, 0, len(usable))
		for _, u := range usable {
			names = append(names, u.Name)
		}
		if len(names) == 0 {
			return nil, errors.New("there are no agents you can hand work to")
		}
		return nil, fmt.Errorf("no agent called %q that you can hand work to. You can use: %s", ref, strings.Join(names, ", "))
	}
	if pinned, ok := directAgent(ctx); ok && pinned != found.UserID {
		return nil, errors.New("this message was addressed to one agent by name; hand it to that agent")
	}
	return found, nil
}

// handoffRole picks the role the tasks go in: the one asked for, else the
// first role the caller and the agent share, else (an admin outside the
// agent's roles) the agent's first role. An agent with no roles of its own
// can only take member-role tasks.
func handoffRole(c *services.Caller, a *usableAgent, asked string) (string, error) {
	asked = strings.TrimSpace(asked)
	if asked != "" {
		if asked != models.RoleMember && !slices.Contains(a.RoleNames, asked) {
			return "", fmt.Errorf("%s doesn't work in the %s role. Its roles: %s", a.Name, asked, strings.Join(a.RoleNames, ", "))
		}
		return asked, nil
	}
	names := slices.Clone(a.RoleNames)
	slices.Sort(names)
	for _, n := range names {
		if slices.Contains(c.Roles, n) {
			return n, nil
		}
	}
	if len(names) > 0 {
		return names[0], nil
	}
	return models.RoleMember, nil
}

// handoffTaskError puts a task-service refusal in the caller's terms.
func handoffTaskError(err error, role string) error {
	switch {
	case errors.Is(err, services.ErrForbidden):
		return fmt.Errorf("you are not in the %s role, so you can't create tasks there", role)
	case errors.Is(err, task.ErrInvalidRole):
		return fmt.Errorf("there is no role called %s", role)
	}
	return err
}

type originKey struct{}

// withOrigin records on ctx where in Slack the request being handled was
// made, for the handoff tool. Only the agent surface sets it: an MCP
// caller is not in a Slack thread.
func withOrigin(ctx context.Context, o slackOrigin) context.Context {
	return context.WithValue(ctx, originKey{}, o)
}

func originFrom(ctx context.Context) slackOrigin {
	o, _ := ctx.Value(originKey{}).(slackOrigin)
	return o
}

type directKey struct{}

// withDirectAgent marks ctx as handling a message addressed to one agent
// by name; see Router.Direct.
func withDirectAgent(ctx context.Context, agentID uuid.UUID) context.Context {
	return context.WithValue(ctx, directKey{}, agentID)
}

func directAgent(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(directKey{}).(uuid.UUID)
	return id, ok
}

// toolHandoffCall is the handoff tool on both surfaces.
func (s *AgentService) toolHandoffCall(ctx context.Context, c *services.Caller, args toolArgs) (string, error) {
	in := HandoffInput{Agent: args.str("agent"), RoleName: args.str("role_scope"), Origin: originFrom(ctx)}
	raw, _ := args["tasks"].([]any)
	for i, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return "", fmt.Errorf("task %d must be an object with a title", i+1)
		}
		ta := toolArgs(m)
		ht := HandoffTask{Title: ta.str("title"), Description: ta.str("description"), Priority: ta.str("priority")}
		if d := ta.str("due_date"); d != "" {
			due, err := time.Parse("2006-01-02", d)
			if err != nil {
				return "", fmt.Errorf("task %d: due_date must be YYYY-MM-DD", i+1)
			}
			ht.DueDate = &due
		}
		in.Tasks = append(in.Tasks, ht)
	}
	res, err := s.Handoff(ctx, c, in)
	if err != nil {
		return "", err
	}
	view := services.HandoffView{Agent: res.Agent, Role: res.Role, InThread: res.InThread}
	for _, t := range res.Tasks {
		view.Tasks = append(view.Tasks, services.HandoffTaskView{ID: t.ID.String(), Title: t.Title})
	}
	return services.FormatHandoff(view), nil
}

// handoffDescription is the handoff tool's description for one caller in
// Kit's own loop: the shared text plus the agents they may use.
func handoffDescription(base string, roster []services.AgentRosterEntry) string {
	return base + "\n\nAgents you can hand work to:\n" + services.FormatAgentRoster(roster)
}
