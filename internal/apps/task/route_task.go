package task

// route_task: in a run about one person, hand a request found in their mail
// to another agent (docs/agent-tasks-and-subagents.md, section 4). Nothing
// the model passes decides where the task goes or how much of the email
// travels. Code checks that the target is on the person's own handoff list
// and still assignable, picks the role, builds the description from a few
// extracted fields, and makes a task with no subject, so the receiving
// agent never gets the person's memory or mail.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/delegations"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
	routeAskMax     = 500
	routeAskedByMax = 200
	routeTitleMax   = 120
	routeKeyMax     = 80
	// routeDeadlineYears bounds a deadline either side of today: a date
	// far off is a misread, not a deadline.
	routeDeadlineYears = 2
)

var (
	// ErrRouteNotSubjectRun: route_task works only in a run about a person.
	ErrRouteNotSubjectRun = errors.New("route_task is only for a run about one person's mail")
	// ErrRouteTarget: the target is not on this person's handoff list, is
	// not an agent, or can no longer be given work by them. One answer for
	// all, so the tool cannot be used to find out which agents exist.
	ErrRouteTarget = errors.New("that agent is not on this person's handoff list, or can't take their work now")
	// ErrRouteClosed: a task with this key was routed before and is closed.
	ErrRouteClosed = errors.New("this request was already routed and the task is closed")
)

// RouteInput is what route_task takes: extracted fields only.
type RouteInput struct {
	Target   string
	Key      string
	Ask      string
	Deadline *time.Time
	AskedBy  string
	Title    string
	// SourceUID names a message of the run's batch the request came from.
	// Code looks it up; the task then remembers its Message-ID, sender and
	// subject so a reply threads under it. 0 means none.
	SourceUID uint32
}

// RouteResult says what happened, and nothing of the task's own content.
type RouteResult struct {
	Commented bool
	Title     string
}

func routeDedupKey(subject, target uuid.UUID, key string) string {
	return fmt.Sprintf("route:%s:%s:%s", subject, target, key)
}

// routeInputError is a field the model can fix and send again.
type routeInputError struct{ msg string }

func (e *routeInputError) Error() string { return e.msg }

// cleanField strips what a reader cannot see (direction overrides,
// zero-width and control characters), collapses whitespace so a field is
// one line, and refuses anything over max (in characters).
func cleanField(name, v string, max int, required bool) (string, error) {
	v = strings.Join(strings.Fields(email.StripInvisible(v)), " ")
	if v == "" && required {
		return "", &routeInputError{name + " is required"}
	}
	if utf8.RuneCountInString(v) > max {
		return "", &routeInputError{fmt.Sprintf("%s is %d characters; at most %d. Say it shorter", name, utf8.RuneCountInString(v), max)}
	}
	return v, nil
}

// validate cleans every field.
func (in RouteInput) validate() (RouteInput, error) {
	var err error
	if in.Key, err = cleanField("key", in.Key, routeKeyMax, true); err != nil {
		return in, err
	}
	if in.Ask, err = cleanField("what is asked", in.Ask, routeAskMax, true); err != nil {
		return in, err
	}
	if in.AskedBy, err = cleanField("who asked", in.AskedBy, routeAskedByMax, false); err != nil {
		return in, err
	}
	if in.Title, err = cleanField("title", in.Title, routeTitleMax, true); err != nil {
		return in, err
	}
	if d := in.Deadline; d != nil && (d.Before(time.Now().AddDate(-routeDeadlineYears, 0, 0)) || d.After(time.Now().AddDate(routeDeadlineYears, 0, 0))) {
		return in, &routeInputError{fmt.Sprintf("deadline must be within %d years of today", routeDeadlineYears)}
	}
	return in, nil
}

// routeDescription builds the task text. It is the only text that travels:
// the fields, in a fixed layout.
func routeDescription(in RouteInput, person, agent string) string {
	var b strings.Builder
	b.WriteString("What is asked: " + in.Ask + "\n")
	if in.AskedBy != "" {
		b.WriteString("Asked by: " + in.AskedBy + "\n")
	}
	if in.Deadline != nil {
		b.WriteString("Deadline: " + in.Deadline.Format("2006-01-02") + "\n")
	}
	fmt.Fprintf(&b, "\nRouted from %s's mail by %s. Only these details were passed on, not the email.", person, agent)
	return b.String()
}

// RouteTask routes a request to another agent. c is the run's agent; the
// person is its subject.
func (s *TaskService) RouteTask(ctx context.Context, c *services.Caller, in RouteInput) (*RouteResult, error) {
	if !isSubjectRun(c) {
		return nil, ErrRouteNotSubjectRun
	}
	in, err := in.validate()
	if err != nil {
		return nil, err
	}
	subject := *c.SubjectUserID
	target, roleID, err := s.routeTarget(ctx, c, subject, in.Target)
	if err != nil {
		return nil, err
	}
	k, batch, err := s.runBatch(ctx, c, subject)
	if err != nil {
		return nil, err
	}
	desc := routeDescription(in, s.userDisplayName(ctx, c.TenantID, subject), s.userDisplayName(ctx, c.TenantID, c.UserID))
	scopeID, roleScope, delegated, err := s.routeScope(ctx, c, subject, target, roleID)
	if err != nil {
		return nil, err
	}
	t, err := newTask(c, CreateInput{
		Title: in.Title, Description: desc, DueDate: in.Deadline, AssigneeUserID: &target,
		DedupKey: routeDedupKey(subject, target, in.Key),
	}, scopeID)
	if err != nil {
		return nil, err
	}
	t.FromMail, t.FromMailUserID = true, &subject
	if err := s.stampRoute(ctx, c, t, k, batch, in.SourceUID, delegated); err != nil {
		return nil, err
	}
	prior, found, err := s.taskByKey(ctx, c.TenantID, t.DedupKey)
	if err != nil {
		return nil, err
	}
	if found {
		return s.commentOnRouted(ctx, c, routeCtx{k, batch, scopeID, roleScope, target}, prior, in, desc)
	}
	if err := takeRunQuota(ctx, s.pool, k, batch, "pending_tasks"); err != nil {
		return nil, err
	}
	existed, err := createTask(ctx, s.pool, t)
	if err != nil || existed {
		returnRunQuota(ctx, s.pool, k, batch)
	}
	if err != nil {
		return nil, fmt.Errorf("creating task: %w", err)
	}
	if existed {
		return s.commentOnRouted(ctx, c, routeCtx{k, batch, scopeID, roleScope, target}, t, in, desc)
	}
	_ = appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", "Routed from a person's mail", "", "")
	notifyAgentWork(ctx, AgentWorkAssigned, c, t)
	return &RouteResult{Title: in.Title}, nil
}

// routeScope picks the scope a routed task lives in. Without a mail.read
// delegation it is the target's role, as always. With one the task carries
// the person's mail, so it is a personal task: the person's own scope, seen
// by them, the agent it is assigned to and admins, never by the role. It
// also returns the role scope, to recognise an earlier task under the key.
func (s *TaskService) routeScope(ctx context.Context, c *services.Caller, subject, target, roleID uuid.UUID) (scope, roleScope uuid.UUID, delegated bool, err error) {
	roleScope, err = models.GetOrCreateScope(ctx, s.pool, c.TenantID, &roleID, nil)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, fmt.Errorf("finding the role's scope: %w", err)
	}
	delegated, err = delegations.Has(ctx, s.pool, c.TenantID, subject, target, delegations.MailRead)
	if err != nil || !delegated {
		return roleScope, roleScope, false, err
	}
	scope, err = models.GetOrCreateScope(ctx, s.pool, c.TenantID, nil, &subject)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, fmt.Errorf("finding the person's scope: %w", err)
	}
	return scope, roleScope, true, nil
}

// stampRoute sets what a routed task carries beyond its fields, all in code:
// the person as its subject when the target holds mail.read from them, and
// the message it replies to when the model named one of this run's batch.
func (s *TaskService) stampRoute(ctx context.Context, c *services.Caller, t *Task, k triageKey, batch *uuid.UUID, uid uint32, delegated bool) error {
	if delegated {
		subject := *c.SubjectUserID
		t.OnBehalfOf = &subject
	}
	if uid == 0 {
		return nil
	}
	m, err := mailInFlight(ctx, s.pool, k, batch, uid)
	if err != nil {
		return err
	}
	t.ReplyMessageID = email.CleanMessageID(strings.TrimSpace(replyID(m.MessageID)))
	t.ReplyFrom, t.ReplySubject = email.CleanLine(m.From), email.CleanLine(m.Subject)
	return nil
}

// replyID is the Message-ID a stored key stands for: the key adds a hash
// after the closing bracket when two messages claimed one ID.
func replyID(key string) string {
	if i := strings.LastIndex(key, ">#"); i >= 0 {
		return key[:i+1]
	}
	return key
}

// taskByKey is the task that already has a dedup key; found is false when
// none does.
func (s *TaskService) taskByKey(ctx context.Context, tenantID uuid.UUID, key string) (t *Task, found bool, err error) {
	t, err = scanTask(s.pool.QueryRow(ctx,
		`SELECT `+taskColumns+` FROM app_tasks t WHERE t.tenant_id = $1 AND t.dedup_key = $2`, tenantID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("looking for a routed task: %w", err)
	}
	return t, true, nil
}

// routeCtx is what one route call has resolved: the run's batch, and the
// scope and agent its task belongs to.
type routeCtx struct {
	k     triageKey
	batch *uuid.UUID
	scope uuid.UUID
	// roleScope is the target's role scope: a task made before a delegation was granted sits there.
	roleScope uuid.UUID
	target    uuid.UUID
}

// commentOnRouted adds the new fields to the open task a first email made,
// rather than a second task. The triage agent cannot see that task (it is
// in another role), so this code does it.
//
// It does so only while that task is still where this route would put it:
// in the role just resolved and on the target's desk. A task that has been
// moved or reassigned since is not written to, and the answer is the same
// as for any refused route. A comment counts against the batch's task
// quota like a new task does.
func (s *TaskService) commentOnRouted(ctx context.Context, c *services.Caller, rc routeCtx, t *Task, in RouteInput, desc string) (*RouteResult, error) {
	if (t.ScopeID != rc.scope && t.ScopeID != rc.roleScope) || t.AssigneeUserID == nil || *t.AssigneeUserID != rc.target {
		return nil, ErrRouteTarget
	}
	if isClosed(t.Status) {
		return nil, ErrRouteClosed
	}
	if err := takeRunQuota(ctx, s.pool, rc.k, rc.batch, "pending_tasks"); err != nil {
		return nil, err
	}
	if err := appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", "Another email about this:\n"+desc, "", ""); err != nil {
		return nil, err
	}
	if t.AssigneeUserID != nil && *t.AssigneeUserID != c.UserID {
		notifyAgentWork(ctx, AgentWorkComment, c, t)
	}
	return &RouteResult{Commented: true, Title: in.Title}, nil
}

// routeTarget resolves the agent and the role its task goes in: the
// target must be on the subject's own list and still assignable by the
// subject, in a role they hold now.
func (s *TaskService) routeTarget(ctx context.Context, c *services.Caller, subject uuid.UUID, ref string) (agent, role uuid.UUID, err error) {
	agent, err = s.resolveAgent(ctx, c.TenantID, ref)
	if errors.Is(err, ErrHandoffNoSuchAgent) {
		return uuid.Nil, uuid.Nil, ErrRouteTarget
	}
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	listed, err := s.onHandoffList(ctx, c.TenantID, subject, agent)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if !listed {
		return uuid.Nil, uuid.Nil, ErrRouteTarget
	}
	person, err := s.subjectCaller(ctx, c.TenantID, subject)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	role, _, ok, err := s.sharedRole(ctx, person, agent)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if !ok {
		return uuid.Nil, uuid.Nil, ErrRouteTarget
	}
	return agent, role, nil
}

// routeToolText renders the tool's reply, and turns what the model can fix
// into text rather than an error.
func routeToolText(res *RouteResult, err error) (string, bool, error) {
	switch {
	case err == nil && res.Commented:
		return fmt.Sprintf("commented: %s (already routed; the new details were added to it)", res.Title), false, nil
	case err == nil:
		return "created: " + res.Title, false, nil
	case errors.Is(err, ErrRouteNotSubjectRun), errors.Is(err, ErrRouteTarget), errors.Is(err, ErrRouteClosed), errors.Is(err, errRunQuota), errors.Is(err, errNotInBatch):
		msg := err.Error()
		if errors.Is(err, errRunQuota) {
			msg = "this run has already made as many tasks as its batch allows. Finish with what you have and say so in the briefing"
		}
		return "Not routed: " + msg + ".", true, nil
	}
	var bad *routeInputError
	if errors.As(err, &bad) {
		return "Not routed: " + bad.msg + ".", true, nil
	}
	return "", false, err
}
