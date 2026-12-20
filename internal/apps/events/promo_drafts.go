package events

// Promo drafts: one task per due promo item for the agent a trigger
// binding names, and what happens when the card it drafts is answered.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps"
	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
)

// The two choices on every promo draft's card. Fixed here, in code: a
// model drafts the copy, but it does not get to decide which choice means
// "mark it done".
const (
	promoApprove = "approve"
	promoDecline = "decline"
)

// maxNewDraftsPerPass keeps the first poll after the binding is made
// on from opening a task for a whole backlog at once. The rest follow on
// later passes, most pressing first (the list is already in that order).
const maxNewDraftsPerPass = 10

func init() {
	agenthooks.OnDraftOptions(promoDraftOptions)
	agenthooks.OnDraftAnswered(promoDraftAnswered)
}

// promoDedupKey is what makes a draft task happen once. The key matches a
// task in any status, so a declined draft is not asked for again on the
// next pass. A cadence step comes round again after each time it is done,
// so its key carries the cycle: the moment it was last done.
func promoDedupKey(it PromoItem) string {
	key := fmt.Sprintf("promo:%s:%s:%s", it.EventID, it.ChannelID, it.StepKey)
	if it.StepKind == StepCadence {
		cycle := "first"
		if it.LastDoneAt != nil {
			cycle = it.LastDoneAt.UTC().Format("20060102T150405")
		}
		key += ":" + cycle
	}
	return key
}

// wantsDraft reports whether an item is copy a person has to post and
// that is due now. Work an automated channel does itself needs no draft.
func wantsDraft(it PromoItem) bool {
	return it.Manual && it.State == PromoTodo && !it.DueAt.After(timeNow())
}

// TriggerPromoDue is the trigger kind a binding uses to have an agent
// draft each promo item as it comes due.
const TriggerPromoDue = "events.promo_due"

// registerPromoTrigger adds the kind. Called from the app's Init.
func registerPromoTrigger() {
	err := agenthooks.RegisterTriggerKind(agenthooks.TriggerKind{
		Name: TriggerPromoDue,
		Description: "A promotion on the events promo list comes due. Opens one task per item for the agent, in the binding's role, " +
			"to draft the copy onto a card for that role's people; approving the card marks the item done, declining leaves it due. " +
			"No settings.",
		PollCron: "9,39 * * * *",
		Poll:     pollPromoDue,
	})
	if err != nil && !errors.Is(err, agenthooks.ErrKindRegistered) {
		slog.Error("registering the events.promo_due trigger kind", "error", err)
	}
}

// pollPromoDue opens a task for each due promo item that does not have
// one. The agents app has already checked the binding (the agent exists,
// is on, and works in the role) and namespaces the dedup key by binding.
func pollPromoDue(ctx context.Context, in agenthooks.PollInput) error {
	app := Instance()
	if app == nil || app.svc == nil || !apps.IsEnabled(ctx, in.Binding.TenantID, AppName) {
		return nil
	}
	tenantID := in.Binding.TenantID
	items, err := app.svc.PromoList(ctx, tenantID)
	if err != nil {
		return err
	}
	opened := 0
	for _, it := range items {
		if !wantsDraft(it) {
			continue
		}
		if opened >= maxNewDraftsPerPass {
			break
		}
		// A draft the old copywriter setting opened carries the bare key.
		if legacy, err := legacyDraftExists(ctx, app.pool, tenantID, promoDedupKey(it)); err != nil || legacy {
			if err != nil {
				return err
			}
			continue
		}
		res, err := in.Open(ctx, agenthooks.TaskSpec{
			Title:       promoDraftTitle(it),
			Description: mustRender("user_promo_draft_task.tmpl", promoDraftBrief(it)),
			DedupKey:    promoDedupKey(it),
		})
		if err != nil {
			return fmt.Errorf("opening a draft task: %w", err)
		}
		if res.Skipped != "" {
			slog.Info("promo drafts: the agent cannot take work", "tenant_id", tenantID, "reason", res.Skipped)
			return nil
		}
		// Written for an existing task too, so a pass that died between
		// the task and its link is healed by the next one.
		if err := linkPromoDraft(ctx, app.pool, tenantID, res.TaskID, it); err != nil {
			return err
		}
		if !res.Existed {
			opened++
		}
	}
	if opened > 0 {
		slog.Info("promo drafts: opened tasks", "tenant_id", tenantID, "count", opened)
	}
	return nil
}

// legacyDraftExists reports whether a task already stands for an item
// under the bare key the setting this kind replaced used: switching to a
// binding must not ask again for what was already drafted.
func legacyDraftExists(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, key string) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM app_tasks WHERE tenant_id = $1 AND dedup_key = $2)`,
		tenantID, key).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("checking for an earlier draft: %w", err)
	}
	return exists, nil
}

func promoDraftTitle(it PromoItem) string {
	title := fmt.Sprintf("Draft %s copy: %s", it.ChannelName, it.EventTitle)
	if it.StepLabel != "" {
		title += " (" + it.StepLabel + ")"
	}
	return title
}

// promoDraftData is what the task's description is rendered from.
type promoDraftData struct {
	EventID, EventTitle, When, Location, Summary, EventURL string
	Channel, SubmitURL, Step, Due                          string
	LastDone, LastURL                                      string
}

func promoDraftBrief(it PromoItem) promoDraftData {
	loc := it.EventStart.Location()
	if tz, err := ResolveTimezone(firstNonEmpty(it.EventTimezone, DefaultTimezone)); err == nil {
		loc = tz
	}
	when := it.EventStart.In(loc).Format("Monday 2 January 2006, 3:04 PM")
	if it.EventAllDay {
		when = it.EventStart.In(loc).Format("Monday 2 January 2006") + " (all day)"
	}
	d := promoDraftData{
		EventID: it.EventID.String(), EventTitle: it.EventTitle, When: when, Location: it.EventLocation,
		Summary: it.EventSummary, EventURL: it.EventURL, Channel: it.ChannelName, SubmitURL: it.SubmitURL,
		Step: firstNonEmpty(it.StepLabel, it.StepKey), Due: it.DueAt.In(loc).Format("2 January 2006"), LastURL: it.LastURL,
	}
	if it.LastDoneAt != nil {
		d.LastDone = it.LastDoneAt.In(loc).Format("2 January 2006")
	}
	return d
}

func linkPromoDraft(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID, it PromoItem) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO app_event_promo_drafts (tenant_id, task_id, event_id, channel_id, step_key)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (task_id) DO NOTHING`, tenantID, taskID, it.EventID, it.ChannelID, it.StepKey)
	if err != nil {
		return fmt.Errorf("linking a draft task to its promo item: %w", err)
	}
	return nil
}

// promoDraft is the link from a draft task to its promo item.
type promoDraft struct {
	EventID, ChannelID uuid.UUID
	StepKey            string
}

func getPromoDraft(ctx context.Context, pool *pgxpool.Pool, tenantID, taskID uuid.UUID) (d promoDraft, ok bool, err error) {
	err = pool.QueryRow(ctx, `
		SELECT event_id, channel_id, step_key FROM app_event_promo_drafts
		WHERE tenant_id = $1 AND task_id = $2`, tenantID, taskID).Scan(&d.EventID, &d.ChannelID, &d.StepKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	if err != nil {
		return d, false, fmt.Errorf("loading promo draft: %w", err)
	}
	return d, true, nil
}

// promoDraftOptions is agenthooks.DraftOptionsProvider: a decision card
// drafted on a promo draft task always carries these two choices.
func promoDraftOptions(ctx context.Context, tenantID, taskID uuid.UUID) []agenthooks.Option {
	app := Instance()
	if app == nil || app.pool == nil {
		return nil
	}
	// A failed lookup still gets the fixed choices: the alternative is the
	// model's own, and a model-written "approve" must never be what marks
	// an item done.
	if _, ok, err := getPromoDraft(ctx, app.pool, tenantID, taskID); err == nil && !ok {
		return nil
	}
	return []agenthooks.Option{
		{ID: promoApprove, Label: "Approve and mark done"},
		{ID: promoDecline, Label: "Decline (leave it due)"},
	}
}

// promoDraftAnswered is agenthooks.DraftAnswerHandler. Approving a promo
// draft marks its item done, here, in code; any other answer leaves the
// item as it was, still due.
func promoDraftAnswered(ctx context.Context, a agenthooks.DraftAnswer) {
	app := Instance()
	if app == nil || app.pool == nil {
		return
	}
	d, ok, err := getPromoDraft(ctx, app.pool, a.TenantID, a.TaskID)
	if err != nil || !ok {
		if err != nil {
			slog.Error("promo draft answered: loading link", "task_id", a.TaskID, "error", err)
		}
		return
	}
	if _, err := app.pool.Exec(ctx, `
		UPDATE app_event_promo_drafts SET answer = $3, answered_by = $4, answered_at = now()
		WHERE tenant_id = $1 AND task_id = $2`, a.TenantID, a.TaskID, a.OptionID, a.AnsweredBy); err != nil {
		slog.Error("promo draft answered: recording", "task_id", a.TaskID, "error", err)
	}
	if a.OptionID != promoApprove {
		return
	}
	if err := app.svc.approvePromoDraft(ctx, a.TenantID, d, a.AnsweredBy); err != nil {
		slog.Error("promo draft approved: marking the item done", "task_id", a.TaskID, "error", err)
	}
}

// approvePromoDraft marks the draft's item done, unless it is no longer
// outstanding: someone may have done it by hand since the draft was
// filed, and marking it again would move a cadence's anchor.
func (s *Service) approvePromoDraft(ctx context.Context, tenantID uuid.UUID, d promoDraft, by uuid.UUID) error {
	items, err := s.PromoList(ctx, tenantID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.EventID != d.EventID || it.ChannelID != d.ChannelID || it.StepKey != d.StepKey {
			continue
		}
		if !it.State.actionable() {
			return nil
		}
		return s.MarkPromo(ctx, tenantID, d.EventID, d.ChannelID, d.StepKey, PromoDone, "",
			"Approved from the copywriter's draft", &by)
	}
	return nil // the item is gone: the event passed or was cancelled
}
