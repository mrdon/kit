package task

// Inbox triage: the email.new_mail trigger's code that runs before the
// model sees anything: which mail is new, which of it this binding is to
// handle, and what it looks like with the hidden text taken out. The poll
// (triage_trigger.go) opens the batch's task, the payload (triage_payload.go)
// builds the run's first message and Settled moves the cursor.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/apps/email"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

const (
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
	// triageMaxPeople bounds how many mailboxes one poll of a binding reads.
	triageMaxPeople = 25
)

func (a *TaskApp) registerTriage() {
	agenthooks.RegisterBriefingGate("task.triage", a.briefingQuota)
	agenthooks.RegisterBuiltin(agenthooks.Builtin{
		Kind:    BuiltinInboxTriage,
		Name:    "Inbox Triage",
		Summary: "Reads each opted-in person's new mail and opens tasks for what needs doing.",
		Charter: mustRender("system_charter_inbox_triage.tmpl", nil),
		Model:   "anthropic:haiku",
		Tools: []string{
			"search_emails", "read_email", toolFindSimilarTasks, "create_task", "create_briefing",
			"save_memory", "search_memories", "forget_memory",
		},
		MaxTurnsPerRun: triageMaxTurns,
		NextStep: "to turn inbox triage on, call create_trigger_binding with kind=\"" + TriggerEmailNewMail + "\", agent=\"{agent}\" and a role. " +
			"Then each person turns it on for themselves (Tasks settings, or set_trigger_optin). {agent} checks their inbox every 15 minutes, " +
			"opens one task about them per batch of new mail, and cannot send or post anything.",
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
// one it dealt with, by date, and nothing that arrived in between is
// skipped.
func (a *TaskApp) triageRenumbered(ctx context.Context, k triageKey) error {
	since := time.Time{}
	if mb, ok, err := getTriageMailbox(ctx, a.svc.pool, k); err != nil {
		return err
	} else if ok {
		since = mb.CreatedAt // nothing was ever settled: everything since the place was set is unread
		if mb.ReadThrough != nil {
			since = *mb.ReadThrough
		}
	}
	_, err := a.triagePlaceAt(ctx, k, since)
	return err
}

// triagePlace returns where a binding reads a person's mailbox from. The
// first time, it is where the retired built-in intake had read to, if the
// person ever used it and no other binding has already placed them (read
// once, never written); otherwise it is the end of the mailbox: no
// history, and nothing skipped after this point.
func (a *TaskApp) triagePlace(ctx context.Context, k triageKey) (triageMailbox, error) {
	mb, ok, err := getTriageMailbox(ctx, a.svc.pool, k)
	if err != nil || ok {
		return mb, err
	}
	since := time.Time{}
	old, err := a.legacyIntake(ctx, k)
	if err != nil {
		return mb, err
	}
	if old.Watermark != nil {
		since = *old.Watermark
	}
	if err := a.copyIntakeNotes(ctx, k, old.Notes); err != nil {
		// Best effort: the note is a convenience, mail must not wait on it.
		slog.Warn("email.new_mail: copying the old intake note", "binding_id", k.BindingID, "user_id", k.UserID, "error", err)
	}
	mb, err = a.triagePlaceAt(ctx, k, since)
	if err != nil {
		return mb, err
	}
	if old.Found {
		// Used once: a binding made later (or this one made again) starts at
		// the end of the mailbox, not at a watermark frozen since this deploy.
		if err := models.DisableEmailIntakeLegacy(ctx, a.svc.pool, k.TenantID, k.UserID); err != nil {
			slog.Warn("email.new_mail: switching off the old intake row", "user_id", k.UserID, "error", err)
		}
	}
	return mb, nil
}

// legacyIntake is what the retired built-in intake left for a person none
// of whose bindings has been placed yet; the zero value otherwise.
func (a *TaskApp) legacyIntake(ctx context.Context, k triageKey) (models.EmailIntakeLegacy, error) {
	var placed bool
	if err := a.svc.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM app_task_triage_mailboxes WHERE tenant_id = $1 AND user_id = $2 AND placed)`,
		k.TenantID, k.UserID).Scan(&placed); err != nil {
		return models.EmailIntakeLegacy{}, fmt.Errorf("checking whether the person was placed: %w", err)
	}
	if placed {
		return models.EmailIntakeLegacy{}, nil
	}
	old, err := models.GetEmailIntakeLegacy(ctx, a.svc.pool, k.TenantID, k.UserID)
	if err != nil || !old.Found {
		return old, err
	}
	if !old.Enabled {
		return models.EmailIntakeLegacy{Found: true}, nil // switched off: nothing of it to carry over
	}
	if old.Watermark != nil && time.Since(*old.Watermark) > legacyWatermarkMaxAge {
		old.Watermark = nil // frozen long ago: start at the mailbox end rather than replay it
	}
	return old, nil
}

// legacyWatermarkMaxAge is how old the old intake's watermark may be and
// still start a cursor.
const legacyWatermarkMaxAge = 7 * 24 * time.Hour

// triagePlaceAt puts the mailbox's place just before the first message
// dated after since, or at its end when since is zero.
func (a *TaskApp) triagePlaceAt(ctx context.Context, k triageKey, since time.Time) (triageMailbox, error) {
	validity, last, err := email.StartingUID(ctx, a.svc.pool, a.enc, k.TenantID, k.UserID, triageInbox, since)
	if err != nil {
		return triageMailbox{}, err
	}
	mb := triageMailbox{UIDValidity: validity, LastUID: last}
	if !since.IsZero() {
		mb.ReadThrough = &since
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
