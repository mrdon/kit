package task

// Inbox triage: the email intake as a named agent's schedule.
//
// It is a second path, not a change to the first. The legacy intake
// (email_intake.go) keeps running for every workspace until an admin
// gives an agent a schedule over the "email_intake" people; while that
// schedule is active the legacy sweep leaves the workspace's mailboxes
// alone, and when it is paused or deleted (or its agent disabled) the
// legacy sweep takes them back. Each path keeps the other's watermark
// moving, so switching either way replays nothing.
//
// What happens here is the code that runs before the model sees anything:
// which mail is new, which of it this mailbox is to handle, and what it
// looks like with the hidden text taken out.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
	// SubjectSetEmailIntake is the people a triage schedule runs for.
	SubjectSetEmailIntake = "email_intake"
	// BuiltinInboxTriage is the kind add_builtin_agent knows the agent by.
	BuiltinInboxTriage = "inbox_triage"

	// triageBatchSize is how many messages one run is shown. A backlog
	// larger than this is worked off oldest first, a batch per run. A
	// message that needs a task costs about three turns (read it, look
	// for a task that covers it, create one), so a full batch fits in
	// triageMaxTurns with room for the briefing and a few memory calls.
	triageBatchSize = 10
	triageMaxTurns  = 40
	triageInbox     = "INBOX"
	// triageMailboxBackoff is how long a mailbox that will not open is
	// left alone between tries.
	triageMailboxBackoff = time.Hour
)

type triageRun = agenthooks.Run

func (a *TaskApp) registerTriage() {
	agenthooks.RegisterSubjectSet(agenthooks.SubjectSet{
		Name:        SubjectSetEmailIntake,
		Description: "Everyone who has turned on email intake for their mailbox (Tasks settings). Each run reads one person's new mail.",
		Subjects:    a.triageSubjects,
		Prepare:     a.prepareTriage,
		Finished:    a.triageFinished,
	})
	agenthooks.RegisterBriefingGate("task.triage", a.briefingQuota)
	agenthooks.RegisterBuiltin(agenthooks.Builtin{
		Kind:    BuiltinInboxTriage,
		Name:    "Inbox Triage",
		Summary: "Reads each person's new mail and opens tasks for what needs doing. Takes over from the built-in email intake while its schedule is on.",
		Charter: mustRender("system_charter_inbox_triage.tmpl", nil),
		Model:   "anthropic:haiku",
		Tools: []string{
			"search_emails", "read_email", toolFindSimilarTasks, "create_task", "create_briefing",
			"save_memory", "search_memories", "forget_memory",
		},
		MaxTurnsPerRun: triageMaxTurns,
		NextStep: "to turn inbox triage on, call schedule_agent with agent=\"{agent}\", subjects=\"" + SubjectSetEmailIntake +
			"\", cron_expr=\"" + triageCron + "\" and instructions=\"" + triageInstructions + "\" From then on {agent} reads the mailboxes and the built-in " +
			"email intake stops reading them; it picks up where the intake left off and replays nothing. To turn it off, pause or delete that " +
			"schedule with update_agent_schedule (or disable {agent}): the built-in intake takes over again from where {agent} got to.",
		Status: a.triageStatus,
		Schedule: &agenthooks.BuiltinSchedule{
			Name: "Inbox triage", Subjects: SubjectSetEmailIntake, CronExpr: triageCron, Instructions: triageInstructions,
		},
	})
}

// briefingQuota counts a briefing against the batch in flight for the run
// that files it, and refuses it past the batch's allowance.
func (a *TaskApp) briefingQuota(ctx context.Context, tenantID, subject uuid.UUID, runTask *uuid.UUID) error {
	c := &services.Caller{TenantID: tenantID, RunTaskID: runTask}
	k, batch, err := a.svc.runBatch(ctx, c, subject)
	if err != nil {
		return err
	}
	err = takeRunQuota(ctx, a.svc.pool, k, batch, "pending_briefings")
	if errors.Is(err, errRunQuota) {
		return errors.New("this run has already filed as many briefings as its batch allows: one for the batch is enough")
	}
	return err
}

// The schedule that turns inbox triage on. The minutes sit between the
// built-in intake's own (6, 21, 36, 51), so the two never look at once.
const (
	triageCron         = "1,16,31,46 * * * *"
	triageInstructions = "Triage the new mail."
)

// triageStatus is the Inbox Triage built-in's console status. Whether
// this agent's schedule is on is the agents app's to say; this adds what
// the built-in email intake is doing, which is decided per workspace.
func (a *TaskApp) triageStatus(ctx context.Context, tenantID, _ uuid.UUID) (agenthooks.BuiltinStatus, error) {
	on, err := a.triageOn(ctx, tenantID)
	if err != nil {
		return agenthooks.BuiltinStatus{}, err
	}
	var people int
	if err := a.svc.pool.QueryRow(ctx,
		`SELECT count(*) FROM app_task_email_intake WHERE tenant_id = $1 AND enabled`, tenantID).Scan(&people); err != nil {
		return agenthooks.BuiltinStatus{}, fmt.Errorf("counting mailboxes with intake on: %w", err)
	}
	st := agenthooks.BuiltinStatus{On: on}
	switch {
	case on:
		st.Legacy = "Kit's built-in email intake is standing down while an agent's triage schedule is on."
	case people == 0:
		st.Legacy = "Kit's built-in email intake has nothing to read: nobody has turned intake on for their mailbox."
	default:
		st.Legacy = "Kit's built-in email intake is reading the mailboxes."
	}
	st.Detail = fmt.Sprintf("%d people have email intake on for their mailbox (Tasks settings).", people)
	return st, nil
}

// TriageOn reports whether an agent has taken over this workspace's
// mailboxes: a schedule over the email-intake people that is not paused
// (active, or running because it is firing this second), owned by an
// agent that is enabled and not deleted. Read straight from the tables;
// the task app does not import the agents app.
func TriageOn(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	return instance.triageOn(ctx, tenantID)
}

func (a *TaskApp) triageOn(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var on bool
	err := a.svc.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM jobs j
			JOIN agent_profiles p ON p.user_id = j.created_by AND p.tenant_id = j.tenant_id
			WHERE j.tenant_id = $1 AND j.job_type = $2 AND j.status IN ('active', 'running')
			  AND j.config->>'subjects' = $3 AND p.enabled AND p.deleted_at IS NULL)`,
		tenantID, models.JobTypeAgentCron, SubjectSetEmailIntake).Scan(&on)
	if err != nil {
		return false, fmt.Errorf("checking whether inbox triage is on: %w", err)
	}
	return on, nil
}

// legacyIntakeYields is the legacy sweep's check. An error counts as
// "triage is on": reading a mailbox twice is the outcome to avoid, and
// the sweep simply tries again on its next tick.
func (a *TaskApp) legacyIntakeYields(ctx context.Context, tenantID uuid.UUID) bool {
	on, err := a.triageOn(ctx, tenantID)
	if err != nil {
		slog.Warn("email intake: could not tell whether inbox triage is on; skipping this sweep", "tenant_id", tenantID, "error", err)
		return true
	}
	return on
}

// legacyYieldsFor is the legacy sweep's check for one person: their
// mailbox is read by an email.new_mail binding that is on, whose agent can
// take its tasks, and that they are opted in to. It is per person, so
// someone who has not opted in (or whose binding is refused) keeps the
// built-in intake. An error counts as "yes": reading a mailbox twice is
// the outcome to avoid.
func (a *TaskApp) legacyYieldsFor(ctx context.Context, tenantID, userID uuid.UUID) bool {
	var yes bool
	err := a.svc.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM trigger_bindings b
			JOIN trigger_optins o ON o.tenant_id = b.tenant_id AND o.binding_id = b.id
			JOIN agent_profiles p ON p.tenant_id = b.tenant_id AND p.user_id = b.agent_user_id
			WHERE b.tenant_id = $1 AND b.kind = $2 AND b.enabled AND b.status <> 'refused'
			  AND o.user_id = $3 AND o.enabled AND p.enabled AND p.deleted_at IS NULL)`,
		tenantID, TriggerEmailNewMail, userID).Scan(&yes)
	if err != nil {
		slog.Warn("email intake: could not tell whether a trigger reads this mailbox; skipping it", "tenant_id", tenantID, "user_id", userID, "error", err)
		return true
	}
	return yes
}

// triageSubjects is who a fire of the schedule runs for: the people with
// intake on whose own intake schedule (Tasks settings) has come due. The
// agent's schedule is how often Kit looks; each person's own schedule
// still decides how often their mailbox is read.
func (a *TaskApp) triageSubjects(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error) {
	if !apps.IsEnabled(ctx, tenantID, a.Name()) {
		return nil, nil
	}
	tenant, err := models.GetTenantByID(ctx, a.svc.pool, tenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant for inbox triage: %w", err)
	}
	intakes, err := models.ListEnabledEmailIntakes(ctx, a.svc.pool, tenantID)
	if err != nil {
		return nil, err
	}
	failing, err := failingMailboxes(ctx, a.svc.pool, tenantID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	// A mailbox that will not open is tried again only now and then, and
	// goes to the back: it must not hold one of the places ahead of
	// mailboxes that work.
	var out, retry []uuid.UUID
	for _, in := range intakes {
		if !emailIntakeDue(in, tenant.Timezone, now) {
			continue
		}
		failedAt, bad := failing[in.UserID]
		switch {
		case !bad:
			out = append(out, in.UserID)
		case now.Sub(failedAt) >= triageMailboxBackoff:
			retry = append(retry, in.UserID)
		}
	}
	out = append(out, retry...)
	if len(out) > emailIntakeMaxUsers {
		out = out[:emailIntakeMaxUsers]
	}
	return out, nil
}

// legacyKey is where the older schedule path keeps a person's place.
func legacyKey(r triageRun) triageKey {
	return triageKey{TenantID: r.TenantID, BindingID: uuid.Nil, UserID: r.Subject}
}

// prepareTriage gathers one run's batch of mail, in code, before any
// model call. It ends the run there when there is nothing to triage.
func (a *TaskApp) prepareTriage(ctx context.Context, r triageRun) (agenthooks.Prepared, error) {
	skip := func(why string) (agenthooks.Prepared, error) { return agenthooks.Prepared{Skip: why}, nil }
	if a.enc == nil {
		return agenthooks.Prepared{}, errors.New("mailbox credentials are not available")
	}
	pool := a.svc.pool
	k := legacyKey(r)
	in, err := models.GetEmailIntake(ctx, pool, r.TenantID, r.Subject)
	if errors.Is(err, models.ErrEmailIntakeNotFound) || (err == nil && (in == nil || !in.Enabled)) {
		return skip("Email intake is off for this person.")
	}
	if err != nil {
		return agenthooks.Prepared{}, err
	}
	if in.ClaimedAt != nil && in.ClaimedAt.After(time.Now().Add(-emailIntakeClaimLease)) {
		// The legacy scan had this mailbox when triage was turned on.
		return skip("A scan started before inbox triage was turned on is still reading this mailbox. It will be read on the next run.")
	}
	mb, err := a.triagePlace(ctx, k, in)
	if errors.Is(err, email.ErrNotConfigured) {
		return skip("This person has not connected a mailbox.")
	}
	if err != nil {
		return agenthooks.Prepared{}, err
	}
	batch, err := email.FetchAfterUID(ctx, pool, a.enc, r.TenantID, r.Subject, triageInbox, mb.LastUID, mb.batchLimit())
	if err != nil {
		return agenthooks.Prepared{}, fmt.Errorf("reading the mailbox: %w", err)
	}
	if batch.UIDValidity != mb.UIDValidity {
		if err := a.triageRenumbered(ctx, k, in); err != nil {
			return agenthooks.Prepared{}, err
		}
		return skip("The mail server renumbered this mailbox. The next run picks up from the mail since the last read.")
	}
	if len(batch.Mails) == 0 {
		return a.triageNothingNew(ctx, r, "No new mail.")
	}
	fresh, last, newest, err := a.claimBatch(ctx, k, r.AgentUserID, r.RunID, batch)
	if err != nil {
		return agenthooks.Prepared{}, err
	}
	if len(fresh) == 0 {
		if err := advanceTriageMailbox(ctx, pool, k, last); err != nil {
			return agenthooks.Prepared{}, err
		}
		return a.triageNothingNew(ctx, r, fmt.Sprintf("No new mail: %d message(s) were other copies of mail already handled.", len(batch.Mails)))
	}
	if err := setTriagePending(ctx, pool, k, r.RunID, last, newest, len(fresh), true); err != nil {
		return agenthooks.Prepared{}, err
	}
	return agenthooks.Prepared{Brief: a.triageBrief(ctx, k, in, fresh, len(batch.Mails)-len(fresh), batch.More)}, nil
}

// batchLimit is how many messages the next run of this mailbox is shown:
// fewer than a full batch after a run could not get through one.
func (mb triageMailbox) batchLimit() int {
	if mb.BatchSize > 0 {
		return min(mb.BatchSize, triageBatchSize)
	}
	return triageBatchSize
}

// triageRenumbered handles a mailbox the server has renumbered: the old
// place means nothing, so it is placed again from the mail since the last
// read, by date, and nothing that arrived in between is skipped.
func (a *TaskApp) triageRenumbered(ctx context.Context, k triageKey, in *models.EmailIntake) error {
	since := time.Time{}
	if in != nil && in.LastScannedAt != nil {
		since = *in.LastScannedAt
	} else if mb, ok, err := getTriageMailbox(ctx, a.svc.pool, k); err != nil {
		return err
	} else if ok {
		// Nothing was ever settled for this person: everything since the
		// place was first set is unread.
		since = mb.CreatedAt
	}
	_, err := a.triagePlaceAt(ctx, k, in, since)
	return err
}

// triageNothingNew ends a run that found nothing to do, stamping the
// person's intake so their own schedule moves on.
func (a *TaskApp) triageNothingNew(ctx context.Context, r triageRun, why string) (agenthooks.Prepared, error) {
	if err := models.StampEmailIntakeRun(ctx, a.svc.pool, r.TenantID, r.Subject); err != nil {
		slog.Warn("inbox triage: stamping an empty run", "tenant_id", r.TenantID, "user_id", r.Subject, "error", err)
	}
	return agenthooks.Prepared{Skip: why}, nil
}

// triagePlace returns where the mailbox is read from. On first read,
// and whenever the legacy scan has moved its watermark since triage last
// looked, the place is taken from the legacy watermark: exactly the mail
// the legacy scan had not yet seen, and no history. A watermark that
// another binding on the same mailbox wrote is not the legacy scan's
// doing: this binding keeps its own place and adopts the mark.
func (a *TaskApp) triagePlace(ctx context.Context, k triageKey, in *models.EmailIntake) (triageMailbox, error) {
	mb, ok, err := getTriageMailbox(ctx, a.svc.pool, k)
	if err != nil {
		return mb, err
	}
	legacyMoved := in != nil && in.LastScannedAt != nil && (mb.LegacyMark == nil || in.LastScannedAt.After(*mb.LegacyMark))
	if ok && legacyMoved {
		wrote, err := a.otherBindingWrote(ctx, k, *in.LastScannedAt)
		if err != nil {
			return mb, err
		}
		if wrote {
			mb.LegacyMark = in.LastScannedAt
			return mb, setTriageLegacyMark(ctx, a.svc.pool, k, mb.LegacyMark)
		}
	}
	if ok && !legacyMoved {
		return mb, nil
	}
	since := time.Time{}
	if in != nil && in.LastScannedAt != nil {
		since = *in.LastScannedAt
	}
	return a.triagePlaceAt(ctx, k, in, since)
}

// otherBindingWrote reports whether another binding's place for this
// person holds exactly this watermark, which only a triage settle writes.
func (a *TaskApp) otherBindingWrote(ctx context.Context, k triageKey, mark time.Time) (bool, error) {
	var yes bool
	err := a.svc.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM app_task_triage_mailboxes
		               WHERE tenant_id = $1 AND user_id = $2 AND binding_id <> $3 AND legacy_mark = $4)`,
		k.TenantID, k.UserID, k.BindingID, mark).Scan(&yes)
	if err != nil {
		return false, fmt.Errorf("checking who wrote the watermark: %w", err)
	}
	return yes, nil
}

// triagePlaceAt puts the mailbox's place just before the first message
// dated after since, or at its end when since is zero.
func (a *TaskApp) triagePlaceAt(ctx context.Context, k triageKey, in *models.EmailIntake, since time.Time) (triageMailbox, error) {
	validity, last, err := email.StartingUID(ctx, a.svc.pool, a.enc, k.TenantID, k.UserID, triageInbox, since)
	if err != nil {
		return triageMailbox{}, err
	}
	mb := triageMailbox{UIDValidity: validity, LastUID: last}
	if in != nil {
		mb.LegacyMark = in.LastScannedAt
	}
	return mb, placeTriageMailbox(ctx, a.svc.pool, k, mb)
}

// claimBatch claims each message for this mailbox and returns the ones
// that are its to handle, the batch's last UID and its newest date.
func (a *TaskApp) claimBatch(ctx context.Context, k triageKey, agent, batchID uuid.UUID, batch *email.Batch) (fresh []email.Mail, last uint32, newest time.Time, err error) {
	for _, m := range batch.Mails {
		last = max(last, m.UID)
		if m.Date.After(newest) {
			newest = m.Date
		}
		mine, err := claimTriageMail(ctx, a.svc.pool, k, agent, batchID, batch.UIDValidity, m)
		if err != nil {
			return nil, 0, newest, err
		}
		if mine {
			fresh = append(fresh, m)
		}
	}
	return fresh, last, newest, nil
}

// subjectCaller is the Caller a person would be, used where a run about
// them needs their roles: which team their tasks belong to, and which
// existing tasks count as theirs.
func (s *TaskService) subjectCaller(ctx context.Context, tenantID, userID uuid.UUID) (*services.Caller, error) {
	tenant, err := models.GetTenantByID(ctx, s.pool, tenantID)
	if err != nil || tenant == nil {
		return nil, fmt.Errorf("loading tenant: %w", err)
	}
	user, err := models.GetUserByID(ctx, s.pool, tenantID, userID)
	if err != nil || user == nil {
		return nil, fmt.Errorf("loading the person this run is about: %w", err)
	}
	cr, err := services.NewRoleService(s.pool).ResolveCallerRoles(ctx, tenant, userID)
	if err != nil {
		return nil, fmt.Errorf("resolving their roles: %w", err)
	}
	return services.NewUserCaller(tenant, user, cr), nil
}
