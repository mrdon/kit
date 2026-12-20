package agents

// Managing an agent's schedules. Admin only, like the rest of agent
// management; one implementation behind both tool surfaces.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
	toolScheduleAgent  = "schedule_agent"
	toolUpdateSchedule = "update_agent_schedule"
	toolListSchedules  = "list_agent_schedules"
)

func init() { agentTools = append(agentTools, scheduleTools...) }

var scheduleTools = []services.ToolMeta{
	{
		Name: toolScheduleAgent,
		Description: "Put an agent on a schedule: at each fire it starts a run with these instructions instead of a task, " +
			"and keeps its summary on the run (list_agent_runs). Set subjects to run once per person in a named group, " +
			"each run about that one person and able to use their own mailbox and what the agent remembers about them. " +
			"A run starts within a few minutes of the fire, a fire missed while Kit was down is not made up, and a fire is " +
			"skipped for anyone whose last run from it is still going. Runs count against the agent's daily budget; " +
			"max_runs_per_task does not apply, since there is no task.",
		Schema: services.PropsReq(map[string]any{
			"agent":        services.Field("string", agentRefDesc),
			"cron_expr":    services.Field("string", "When to fire: minute hour day-of-month month day-of-week, in the workspace's timezone."),
			"instructions": services.Field("string", "What the agent should do each time. It sees this and its charter, not this conversation."),
			"name":         services.Field("string", "Optional short label for the schedule."),
			"subjects":     services.Field("string", "Optional group of people to run for, one run each. list_agent_schedules names the groups there are. A group can have one schedule per workspace."),
		}, "agent", "cron_expr", "instructions"),
		AdminOnly: true,
	},
	{
		Name: toolUpdateSchedule,
		Description: "Change, pause, resume or delete an agent's schedule. Pausing stops new runs and leaves a run already going to finish; " +
			"resuming picks up at the next fire, without making up the ones missed.",
		Schema: services.PropsReq(map[string]any{
			"schedule_id":  services.Field("string", "The schedule's UUID, from list_agent_schedules."),
			"cron_expr":    services.Field("string", "New cron expression."),
			"instructions": services.Field("string", "New instructions. Replaces the old ones."),
			"name":         services.Field("string", "New label."),
			"paused":       services.Field("boolean", "true pauses the schedule, false resumes it."),
			"delete":       services.Field("boolean", "true removes the schedule. Its past runs are kept."),
		}, "schedule_id"),
		AdminOnly: true,
	},
	{
		Name:        toolListSchedules,
		Description: "List agents' schedules: when each fires, who it runs for, whether it is paused, and when it last fired. Also names the groups of people a schedule can run for.",
		Schema: services.Props(map[string]any{
			"agent": services.Field("string", "Only this agent's schedules (name or UUID). Omit for all."),
		}),
		AdminOnly: true,
	},
}

// Schedule is one agent schedule, for display.
type Schedule struct {
	ID           uuid.UUID
	AgentUserID  uuid.UUID
	AgentName    string
	Name         string
	CronExpr     string
	Timezone     string
	Instructions string
	Subjects     string
	Paused       bool
	NextRunAt    time.Time
	LastRunAt    *time.Time
	LastError    string
}

// ScheduleInput is what schedule_agent takes.
type ScheduleInput struct {
	Agent        string
	Name         string
	CronExpr     string
	Instructions string
	Subjects     string
}

// ErrScheduleNotFound is returned for a schedule id that names none.
var ErrScheduleNotFound = errors.New("no such schedule; list_agent_schedules shows the ones there are")

// CreateSchedule puts an agent on a schedule.
func (s *AgentService) CreateSchedule(ctx context.Context, c *services.Caller, in ScheduleInput) (*Schedule, error) {
	a, err := s.resolveForAdmin(ctx, c, in.Agent)
	if err != nil {
		return nil, err
	}
	tenant, err := models.GetTenantByID(ctx, s.pool, c.TenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", errors.Join(err, services.ErrNotFound))
	}
	tz := tenant.Timezone
	if tz == "" {
		tz = "UTC"
	}
	in.Instructions, in.Subjects = strings.TrimSpace(in.Instructions), strings.TrimSpace(in.Subjects)
	if in.Instructions == "" {
		return nil, errors.New("instructions is required: say what the agent should do each time")
	}
	if _, err := models.NextCronRun(in.CronExpr, tz, time.Now()); err != nil {
		return nil, fmt.Errorf("cron_expr %q is not a cron expression: %w", in.CronExpr, err)
	}
	if err := s.checkSubjects(ctx, c.TenantID, in.Subjects); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = oneLine(in.Instructions, 60)
	}
	cfg, err := json.Marshal(scheduleConfig{Instructions: in.Instructions, Subjects: in.Subjects})
	if err != nil {
		return nil, fmt.Errorf("encoding schedule: %w", err)
	}
	var job *models.Job
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var txErr error
		job, txErr = models.CreateAgentCronJobTx(ctx, tx, c.TenantID, a.UserID, name, in.CronExpr, tz, cfg)
		return txErr
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "jobs_agent_cron_subjects" {
		// Another call made the group's schedule between the check
		// above and this insert.
		return nil, fmt.Errorf("the %q group already has a schedule; change or delete that one with update_agent_schedule", in.Subjects)
	}
	if err != nil {
		return nil, err
	}
	if err := s.recordVersion(ctx, c, a.UserID); err != nil {
		return nil, err
	}
	return scheduleFromJob(job, a.Name), nil
}

// checkSubjects refuses a subject set that does not exist or already has
// a schedule: two schedules over the same people would each do the work.
func (s *AgentService) checkSubjects(ctx context.Context, tenantID uuid.UUID, subjects string) error {
	if subjects == "" {
		return nil
	}
	if _, ok := agenthooks.SubjectSetByName(subjects); !ok {
		return fmt.Errorf("there is no group of people called %q. The groups are:\n%s", subjects, subjectSetsText())
	}
	existing, err := models.ListAgentCronJobs(ctx, s.pool, tenantID, nil)
	if err != nil {
		return err
	}
	for i := range existing {
		if cfg, _ := parseScheduleConfig(existing[i].Config); cfg.Subjects == subjects {
			return fmt.Errorf("the %q group already has a schedule (%s); change or delete that one with update_agent_schedule", subjects, existing[i].ID)
		}
	}
	return nil
}

// ListSchedules returns the tenant's schedules, optionally one agent's.
func (s *AgentService) ListSchedules(ctx context.Context, c *services.Caller, agentRef string) ([]Schedule, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	var agentID *uuid.UUID
	if strings.TrimSpace(agentRef) != "" {
		a, err := s.resolve(ctx, c.TenantID, agentRef)
		if err != nil {
			return nil, err
		}
		agentID = &a.UserID
	}
	jobs, err := models.ListAgentCronJobs(ctx, s.pool, c.TenantID, agentID)
	if err != nil {
		return nil, err
	}
	names := map[uuid.UUID]string{}
	out := make([]Schedule, 0, len(jobs))
	for i := range jobs {
		id := jobs[i].CreatedBy
		if _, ok := names[id]; !ok {
			names[id] = id.String()
			if a, err := getAgent(ctx, s.pool, c.TenantID, id); err == nil && a != nil {
				names[id] = a.Name
			}
		}
		out = append(out, *scheduleFromJob(&jobs[i], names[id]))
	}
	return out, nil
}

// ScheduleUpdate is a sparse change to a schedule.
type ScheduleUpdate struct {
	CronExpr     *string
	Instructions *string
	Name         *string
	Paused       *bool
	Delete       bool
}

// UpdateSchedule changes, pauses, resumes or deletes a schedule.
func (s *AgentService) UpdateSchedule(ctx context.Context, c *services.Caller, id uuid.UUID, u ScheduleUpdate) (*Schedule, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	job, err := models.GetJob(ctx, s.pool, c.TenantID, id)
	if err != nil {
		return nil, err
	}
	if job == nil || job.JobType != models.JobTypeAgentCron {
		return nil, ErrScheduleNotFound
	}
	if u.Delete {
		if _, err := models.DeleteAgentCronJobs(ctx, s.pool, c.TenantID, job.CreatedBy, &job.ID); err != nil {
			return nil, err
		}
		return nil, s.recordVersion(ctx, c, job.CreatedBy)
	}
	raw, next, err := mergeSchedule(job, u)
	if err != nil {
		return nil, err
	}
	// One transaction: a pause refused because the schedule is firing
	// must not leave the rest of the change applied with no version.
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		if err := models.UpdateAgentCronJobTx(ctx, tx, c.TenantID, id, job.Description, job.CronExpr, raw, next); err != nil {
			return err
		}
		if u.Paused == nil {
			return nil
		}
		return models.SetAgentCronJobPausedTx(ctx, tx, c.TenantID, id, *u.Paused, next)
	})
	if err != nil {
		return nil, err
	}
	job, err = models.GetJob(ctx, s.pool, c.TenantID, id)
	if err != nil || job == nil {
		return nil, errors.Join(err, ErrScheduleNotFound)
	}
	if err := s.recordVersion(ctx, c, job.CreatedBy); err != nil {
		return nil, err
	}
	return scheduleFromJob(job, s.agentName(ctx, &Run{TenantID: c.TenantID, AgentUserID: job.CreatedBy})), nil
}

// mergeSchedule applies u to the loaded schedule row and returns its new
// config and next fire.
func mergeSchedule(job *models.Job, u ScheduleUpdate) ([]byte, time.Time, error) {
	cfg, err := parseScheduleConfig(job.Config)
	if err != nil {
		return nil, time.Time{}, err
	}
	if u.CronExpr != nil {
		job.CronExpr = strings.TrimSpace(*u.CronExpr)
	}
	if u.Name != nil && strings.TrimSpace(*u.Name) != "" {
		job.Description = strings.TrimSpace(*u.Name)
	}
	if u.Instructions != nil {
		if cfg.Instructions = strings.TrimSpace(*u.Instructions); cfg.Instructions == "" {
			return nil, time.Time{}, errors.New("instructions can't be empty")
		}
	}
	next, err := models.NextCronRun(job.CronExpr, job.Timezone, time.Now())
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("cron_expr %q is not a cron expression: %w", job.CronExpr, err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("encoding schedule: %w", err)
	}
	return raw, next, nil
}

func scheduleFromJob(j *models.Job, agentName string) *Schedule {
	cfg, _ := parseScheduleConfig(j.Config)
	out := &Schedule{
		ID: j.ID, AgentUserID: j.CreatedBy, AgentName: agentName, Name: j.Description,
		CronExpr: j.CronExpr, Timezone: j.Timezone, Instructions: cfg.Instructions,
		Subjects: cfg.Subjects, Paused: j.Status == models.JobStatusInactive,
		NextRunAt: j.NextRunAt, LastRunAt: j.LastRunAt,
	}
	if j.LastError != nil {
		out.LastError = *j.LastError
	}
	return out
}

// scheduleTool runs the three schedule tools for both surfaces.
func (s *AgentService) scheduleTool(ctx context.Context, c *services.Caller, name string, args toolArgs) (string, error) {
	switch name {
	case toolScheduleAgent:
		sched, err := s.CreateSchedule(ctx, c, ScheduleInput{
			Agent: args.str("agent"), Name: args.str("name"), CronExpr: args.str("cron_expr"),
			Instructions: args.str("instructions"), Subjects: args.str("subjects"),
		})
		if err != nil {
			return "", err
		}
		return "Scheduled.\n\n" + formatSchedules([]Schedule{*sched}), nil
	case toolUpdateSchedule:
		id, err := uuid.Parse(args.str("schedule_id"))
		if err != nil {
			return "", errors.New("schedule_id must be a UUID (see list_agent_schedules)")
		}
		sched, err := s.UpdateSchedule(ctx, c, id, ScheduleUpdate{
			CronExpr: args.strPtr("cron_expr"), Instructions: args.strPtr("instructions"),
			Name: args.strPtr("name"), Paused: args.boolPtr("paused"), Delete: args.boolean("delete"),
		})
		if err != nil {
			return "", err
		}
		if sched == nil {
			return "Schedule deleted. Its past runs are kept.", nil
		}
		return "Updated.\n\n" + formatSchedules([]Schedule{*sched}), nil
	}
	scheds, err := s.ListSchedules(ctx, c, args.str("agent"))
	if err != nil {
		return "", err
	}
	out := "No schedules."
	if len(scheds) > 0 {
		out = formatSchedules(scheds)
	}
	return out + "\n\nGroups a schedule can run for (subjects):\n" + subjectSetsText(), nil
}

func formatSchedules(scheds []Schedule) string {
	var b strings.Builder
	for i := range scheds {
		sc := &scheds[i]
		state := "next " + sc.NextRunAt.UTC().Format("2006-01-02 15:04 UTC")
		if sc.Paused {
			state = "PAUSED"
		}
		fmt.Fprintf(&b, "- %s: %q, cron %s (%s), %s [schedule_id:%s]\n", sc.AgentName, sc.Name, sc.CronExpr, sc.Timezone, state, sc.ID)
		if sc.Subjects != "" {
			fmt.Fprintf(&b, "    one run per person in: %s\n", sc.Subjects)
		}
		if sc.LastRunAt != nil {
			fmt.Fprintf(&b, "    last fired %s\n", sc.LastRunAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		if sc.LastError != "" {
			fmt.Fprintf(&b, "    last error: %s\n", sc.LastError)
		}
		fmt.Fprintf(&b, "    instructions: %s\n", oneLine(sc.Instructions, 200))
	}
	return strings.TrimRight(b.String(), "\n")
}

func subjectSetsText() string {
	sets := agenthooks.SubjectSets()
	if len(sets) == 0 {
		return "(none)"
	}
	var b strings.Builder
	for _, set := range sets {
		fmt.Fprintf(&b, "- %s: %s\n", set.Name, set.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}
