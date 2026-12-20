package task

// Tasks made and found in a run about one person, and cancelling a task
// with a reason, which is how a person teaches the triage agent what to
// leave alone.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// ErrSubjectHasNoRole is returned when a task is being made for a person
// whose team cannot be told: several roles and no primary one, or none.
var ErrSubjectHasNoRole = errors.New("the person has no single role to own the task")

// emailDedupKey is the key that makes one task per message. It names the
// mailbox's owner, since a UID only means something within one mailbox,
// and is the same on every path that can make a task from mail (the
// legacy scan, a triage run, MCP), so they cannot duplicate each other.
func emailDedupKey(mailboxOwner uuid.UUID, uid uint32) string {
	return fmt.Sprintf("email:%s:%d", mailboxOwner, uid)
}

// isSubjectRun reports whether c is a named agent in a run about one
// person.
func isSubjectRun(c *services.Caller) bool {
	return c != nil && c.AgentUser && c.SubjectUserID != nil
}

// CreateForSubject creates a task in a run about one person. Where the
// task goes is not the agent's choice, and so not anything the material
// it read can influence: the role is the one the person's own new tasks
// default to (their primary role, or their only role, exactly as when
// they create a task themselves or the legacy intake does for them), and
// the task is assigned to them. in.RoleName and in.AssigneeUserID are
// ignored. The task has no subject of its own: it is the person's task
// now, not work for the agent.
func (s *TaskService) CreateForSubject(ctx context.Context, c *services.Caller, in CreateInput, sourceEmailUID uint32) (*Task, error) {
	if !isSubjectRun(c) {
		return nil, services.ErrForbidden
	}
	subject := *c.SubjectUserID
	person, err := s.subjectCaller(ctx, c.TenantID, subject)
	if err != nil {
		return nil, err
	}
	scopeID, err := s.resolveTaskRole(ctx, person, "")
	if errors.Is(err, ErrPrimaryRoleNotSet) {
		return nil, ErrSubjectHasNoRole
	}
	if err != nil {
		return nil, err
	}
	in.RoleName, in.AssigneeUserID, in.DedupKey = "", &subject, ""
	in.OriginSlackChannel, in.OriginSlackThreadTS, in.OriginSlackMessageTS = "", "", ""
	if sourceEmailUID != 0 {
		in.DedupKey = emailDedupKey(subject, sourceEmailUID)
	}
	t, err := newTask(c, in, scopeID)
	if err != nil {
		return nil, err
	}
	existed, err := createTask(ctx, s.pool, t)
	if err != nil {
		return nil, fmt.Errorf("creating task: %w", err)
	}
	if existed {
		return t, ErrDuplicateTask
	}
	_ = appendEvent(ctx, s.pool, c.TenantID, t.ID, &c.UserID, "comment", "Created task from an email", "", "")
	if sourceEmailUID != 0 {
		if err := linkTriageTask(ctx, s.pool, c.TenantID, subject, sourceEmailUID, t.ID); err != nil {
			return t, err
		}
	}
	if s.app != nil && s.app.llm != nil {
		go runResolutionSuggester(s.pool, s.app.llm, *person, *t)
		go runCategorizer(s.pool, s.app.llm, *person, *t)
	}
	return t, nil
}

// SimilarTask is one find_similar_tasks hit.
type SimilarTask struct {
	ID        uuid.UUID
	Title     string
	Status    string
	Role      string
	Assignee  string
	CreatedAt time.Time
	ClosedAt  *time.Time
	// MailFrom and MailSubject are set when the task came from an email.
	MailFrom, MailSubject string
}

const (
	similarDefault = 8
	similarMax     = 25
	similarWords   = 24
)

var wordRE = regexp.MustCompile(`[\p{L}\p{N}]{2,}`)

// similarQuery turns free text into an OR of its words for to_tsquery.
// Only letters and digits survive, so nothing in it is query syntax.
func similarQuery(text string) string {
	seen := map[string]bool{}
	var words []string
	for _, w := range wordRE.FindAllString(strings.ToLower(text), -1) {
		if !seen[w] && len(words) < similarWords {
			seen[w] = true
			words = append(words, w)
		}
	}
	return strings.Join(words, " | ")
}

// FindSimilar returns the tasks that best match text, open or closed,
// best first. It reads what the caller may read: an admin everything, a
// person and an agent their roles' tasks, and an agent in a run about one
// person that person's roles' tasks (the tasks a duplicate would sit
// beside), never more than that even if the person is an admin.
func (s *TaskService) FindSimilar(ctx context.Context, c *services.Caller, text string, limit int) ([]SimilarTask, error) {
	q := similarQuery(text)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = similarDefault
	}
	limit = min(limit, similarMax)
	roleIDs := c.RoleIDs
	all := c.IsAdmin
	if isSubjectRun(c) {
		person, err := s.subjectCaller(ctx, c.TenantID, *c.SubjectUserID)
		if err != nil {
			return nil, err
		}
		roleIDs, all = person.RoleIDs, false
	}
	if roleIDs == nil {
		roleIDs = []uuid.UUID{}
	}
	rows, err := s.pool.Query(ctx, similarSQL, c.TenantID, q, all, roleIDs, limit)
	if err != nil {
		return nil, fmt.Errorf("finding similar tasks: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (SimilarTask, error) {
		var t SimilarTask
		err := row.Scan(&t.ID, &t.Title, &t.Status, &t.Role, &t.Assignee, &t.CreatedAt, &t.ClosedAt, &t.MailFrom, &t.MailSubject)
		return t, err
	})
}

const similarSQL = `
	WITH q AS (SELECT to_tsquery('english', $2) AS query),
	hits AS (
		SELECT t.id, t.title, t.status, COALESCE(r.name, '') AS role, COALESCE(u.display_name, '') AS assignee,
		       t.created_at, t.closed_at, COALESCE(m.from_addr, '') AS mail_from, COALESCE(m.subject, '') AS mail_subject,
		       to_tsvector('english', coalesce(t.title, '') || ' ' || coalesce(t.description, '') || ' ' ||
		                   coalesce(m.from_addr, '') || ' ' || coalesce(m.subject, '')) AS doc
		FROM app_tasks t
		JOIN scopes sc ON sc.id = t.scope_id AND sc.tenant_id = t.tenant_id
		LEFT JOIN roles r ON r.id = sc.role_id AND r.tenant_id = t.tenant_id
		LEFT JOIN users u ON u.id = t.assignee_user_id AND u.tenant_id = t.tenant_id
		LEFT JOIN LATERAL (
			SELECT from_addr, subject FROM app_task_triage_mail tm
			WHERE tm.tenant_id = t.tenant_id AND tm.task_id = t.id ORDER BY tm.created_at LIMIT 1) m ON true
		WHERE t.tenant_id = $1 AND ($3 OR sc.role_id = ANY($4))
	)
	SELECT h.id, h.title, h.status, h.role, h.assignee, h.created_at, h.closed_at, h.mail_from, h.mail_subject
	FROM hits h, q
	WHERE h.doc @@ q.query
	ORDER BY ts_rank(h.doc, q.query) DESC, h.created_at DESC
	LIMIT $5`

// FormatSimilarTasks renders find_similar_tasks for both surfaces.
func FormatSimilarTasks(found []SimilarTask) string {
	if len(found) == 0 {
		return "No similar tasks, open or closed."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d similar task(s), best match first (closed ones included):\n", len(found))
	for _, t := range found {
		fmt.Fprintf(&b, "- [%s] %s | %s", t.ID, t.Title, t.Status)
		if t.ClosedAt != nil {
			b.WriteString(" " + t.ClosedAt.Format("2006-01-02"))
		}
		if t.Role != "" {
			b.WriteString(" | role " + t.Role)
		}
		if t.Assignee != "" {
			b.WriteString(" | " + t.Assignee)
		}
		b.WriteString(" | created " + t.CreatedAt.Format("2006-01-02"))
		if t.MailFrom != "" || t.MailSubject != "" {
			fmt.Fprintf(&b, " | from an email: %s, %q", t.MailFrom, t.MailSubject)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// CancelResult is what cancel_task did and what it can offer next.
type CancelResult struct {
	Task *Task
	// WasCancelled is true when the task was already cancelled.
	WasCancelled bool
	// Source is the email the task came from, when a triage run made it.
	Source *triageSource
	// AgentName is the agent that made it.
	AgentName string
	// CanTeach is true when the caller is the person whose mailbox the
	// email was in: only they can tell the agent to ignore similar mail.
	CanTeach bool
	// Rule is the instruction saved for the agent, when one was.
	Rule string
}

// CancelWithReason cancels a task, recording why, and (ignoreSimilar)
// tells the triage agent that made it to leave similar mail alone. That
// rule is saved here, in code, as the person: a standing instruction in
// the memory the agent holds about them and nobody else, so it steers
// that agent's runs about that person only.
func (s *TaskService) CancelWithReason(ctx context.Context, c *services.Caller, taskID uuid.UUID, reason string, ignoreSimilar bool) (*CancelResult, error) {
	t, _, err := s.Get(ctx, c, taskID)
	if err != nil {
		return nil, err
	}
	res := &CancelResult{Task: t, WasCancelled: t.Status == "cancelled"}
	if !res.WasCancelled {
		if res.Task, err = s.Cancel(ctx, c, taskID, reason); err != nil {
			return nil, err
		}
	}
	src, ok, err := getTriageSource(ctx, s.pool, c.TenantID, taskID)
	if err != nil || !ok {
		return res, err
	}
	res.Source = &src
	res.AgentName = s.userDisplayName(ctx, c.TenantID, src.AgentUserID)
	res.CanTeach = !c.AgentUser && c.UserID == src.UserID && res.AgentName != ""
	if !ignoreSimilar || !res.CanTeach {
		return res, nil
	}
	rule := ignoreRule(s.userDisplayName(ctx, c.TenantID, c.UserID), src, reason)
	_, err = services.NewMemoryService(s.pool).SaveMemory(ctx, c, services.MemorySave{
		Scope: models.MemoryClassAgentUser, Agent: res.AgentName, Kind: models.MemoryKindFeedback,
		Name:        ignoreRuleName(src),
		Description: "Mail to ignore, from a task that was cancelled",
		Content:     rule,
	})
	if err != nil {
		return res, fmt.Errorf("saving the ignore rule: %w", err)
	}
	res.Rule = rule
	return res, nil
}

func (s *TaskService) userDisplayName(ctx context.Context, tenantID, userID uuid.UUID) string {
	u, err := models.GetUserByID(ctx, s.pool, tenantID, userID)
	if err != nil || u == nil || u.DisplayName == nil {
		return ""
	}
	return *u.DisplayName
}

// ignoreRule is the instruction saved for the agent. The sender and
// subject came from an email, so they are quoted and short; they were
// already cut to one line with nothing invisible when the mail was read.
func ignoreRule(person string, src triageSource, reason string) string {
	if person == "" {
		person = "They"
	}
	rule := fmt.Sprintf("Do not create tasks for mail like this one: from %q, subject %q. %s cancelled the task it produced and asked for similar mail to be ignored.",
		clip(src.From, 120), clip(src.Subject, 120), person)
	if reason = strings.TrimSpace(reason); reason != "" {
		rule += " Their reason: " + clip(strings.Join(strings.Fields(reason), " "), 300)
	}
	return rule
}

func ignoreRuleName(src triageSource) string {
	who := src.From
	if who == "" {
		who = src.Subject
	}
	return "ignore: " + clip(who, 60)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
