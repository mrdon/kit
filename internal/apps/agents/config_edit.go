package agents

// Whole-configuration edits: the console's form (profile, roles and tools
// saved together) and putting an old version back. Both are built from
// the same per-part methods the tools call (Update, SetRoles, GrantTool,
// RevokeTool and the schedule methods), so every check those make applies
// here, and both write exactly one version for the whole edit.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

// ConfigEdit is one edit to an agent. Nil parts are left as they are;
// Roles and Tools, when set, are the complete lists.
type ConfigEdit struct {
	UpdateInput
	Roles *[]string
	Tools *[]string
}

// checkTools refuses a list holding a tool that can't be granted.
func checkTools(tools []string) ([]string, error) {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		t = strings.TrimSpace(t)
		if t == "" || slices.Contains(out, t) {
			continue
		}
		if !isGrantable(t) {
			return nil, fmt.Errorf("%q: %w", t, ErrToolUnknown)
		}
		out = append(out, t)
	}
	return out, nil
}

// checkEdit runs every check an edit will meet before any of it is
// written, so a refused edit changes nothing.
func (s *AgentService) checkEdit(ctx context.Context, a *Agent, edit *ConfigEdit) error {
	next := *a
	applyUpdate(&next, edit.UpdateInput)
	if err := validateAgent(&next); err != nil {
		return err
	}
	if !strings.EqualFold(next.Name, a.Name) {
		if err := s.checkName(ctx, a.TenantID, next.Name); err != nil {
			return err
		}
	}
	if edit.Roles != nil {
		if _, err := s.checkRoles(ctx, a.TenantID, *edit.Roles); err != nil {
			return err
		}
	}
	if edit.Tools != nil {
		tools, err := checkTools(*edit.Tools)
		if err != nil {
			return err
		}
		edit.Tools = &tools
	}
	return nil
}

// SaveConfig applies an edit and writes one version for it. Admin only.
func (s *AgentService) SaveConfig(ctx context.Context, c *services.Caller, ref string, edit ConfigEdit) (*AgentDetail, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	if err := s.checkEdit(ctx, a, &edit); err != nil {
		return nil, err
	}
	applyErr := s.applyEdit(asBatch(ctx), c, a, edit)
	// Whatever part was applied is recorded, so the history never lags
	// behind the agent.
	if _, err := s.writeVersion(ctx, c, a.UserID, nil); err != nil {
		return nil, errors.Join(applyErr, err)
	}
	if applyErr != nil {
		return nil, applyErr
	}
	return s.detail(ctx, c.TenantID, a.UserID)
}

// applyEdit makes the changes of an edit, part by part, through the same
// methods the tools use.
func (s *AgentService) applyEdit(ctx context.Context, c *services.Caller, a *Agent, edit ConfigEdit) error {
	ref := a.UserID.String()
	if edit.UpdateInput != (UpdateInput{}) {
		if _, err := s.Update(ctx, c, ref, edit.UpdateInput); err != nil {
			return err
		}
	}
	if edit.Roles != nil {
		if _, err := s.SetRoles(ctx, c, ref, *edit.Roles); err != nil {
			return err
		}
	}
	if edit.Tools == nil {
		return nil
	}
	have, err := listGrantedTools(ctx, s.pool, c.TenantID, a.UserID)
	if err != nil {
		return err
	}
	for _, t := range have {
		if !slices.Contains(*edit.Tools, t) {
			if _, err := s.RevokeTool(ctx, c, ref, t); err != nil {
				return err
			}
		}
	}
	for _, t := range *edit.Tools {
		if !slices.Contains(have, t) {
			if _, err := s.GrantTool(ctx, c, ref, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// CreateConfigured makes an agent with its roles and tools in one step
// and one version. If a later part fails the agent is removed again.
// Admin only.
func (s *AgentService) CreateConfigured(ctx context.Context, c *services.Caller, in CreateInput, roles, tools []string) (*AgentDetail, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	if _, err := s.checkRoles(ctx, c.TenantID, roles); err != nil {
		return nil, err
	}
	tools, err := checkTools(tools)
	if err != nil {
		return nil, err
	}
	inner := asBatch(ctx)
	d, err := s.Create(inner, c, in)
	if err != nil {
		return nil, err
	}
	a := &d.Agent
	if err := s.applyEdit(inner, c, a, ConfigEdit{Roles: &roles, Tools: &tools}); err != nil {
		if _, derr := s.Delete(ctx, c, a.UserID.String()); derr != nil {
			return nil, errors.Join(err, fmt.Errorf("removing the half-made agent: %w", derr))
		}
		return nil, err
	}
	return s.recorded(ctx, c, a.UserID)
}

// RestoreResult is what putting a version back did.
type RestoreResult struct {
	Agent *AgentDetail
	// Version is the new version the restore wrote; nil when the agent
	// already matched the old one.
	Version *ConfigVersion
	// Notes say what a restore deliberately left alone.
	Notes []string
}

// Restore makes an agent's configuration what it was at an earlier
// version, and records that as a new version. It is an edit like any
// other: admin only, and every part passes the checks a fresh edit would
// (a tool that can no longer be granted, a role that is gone or a name
// since taken refuses the whole restore).
//
// Two switches are never moved by a restore, because flipping them starts
// or stops work: whether the agent is enabled, and whether a schedule is
// paused. A schedule the restore has to re-create comes back paused.
func (s *AgentService) Restore(ctx context.Context, c *services.Caller, ref string, version int) (*RestoreResult, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	old, err := getVersion(ctx, s.pool, c.TenantID, a.UserID, version)
	if err != nil {
		return nil, err
	}
	if old == nil {
		return nil, ErrVersionNotFound
	}
	cfg := old.Config
	edit := ConfigEdit{
		UpdateInput: UpdateInput{
			Name: &cfg.Name, Description: &cfg.Charter, Model: &cfg.Model, IconEmoji: &cfg.IconEmoji,
			HomeChannel: &cfg.HomeChannel, MaxTurnsPerRun: &cfg.MaxTurnsPerRun,
			MaxRunsPerTask: &cfg.MaxRunsPerTask, DailyBudgetUSD: &cfg.DailyBudgetUSD,
		},
		Roles: &cfg.Roles, Tools: &cfg.Tools,
	}
	if err := s.checkEdit(ctx, a, &edit); err != nil {
		return nil, fmt.Errorf("v%d can't be restored as it stands: %w", version, err)
	}
	inner := asBatch(WithChangeSource(ctx, SourceRestore))
	res := &RestoreResult{}
	applyErr := s.applyEdit(inner, c, a, edit)
	if applyErr == nil {
		res.Notes, applyErr = s.restoreSchedules(inner, c, a, cfg.Schedules)
	}
	if cfg.Enabled != a.Enabled {
		res.Notes = append(res.Notes, fmt.Sprintf("%s was %s at v%d and is %s now; a restore does not switch an agent on or off.",
			a.Name, enabledWord(cfg.Enabled), version, enabledWord(a.Enabled)))
	}
	v, err := s.writeVersion(WithChangeSource(ctx, SourceRestore), c, a.UserID, &version)
	if err != nil {
		return nil, errors.Join(applyErr, err)
	}
	if applyErr != nil {
		return nil, applyErr
	}
	res.Version = v
	res.Agent, err = s.detail(ctx, c.TenantID, a.UserID)
	return res, err
}

func enabledWord(on bool) string {
	if on {
		return "enabled"
	}
	return "disabled"
}

// pairSchedules pairs each wanted schedule with a current one: by id,
// else by content. used marks the current ones that found a partner.
func pairSchedules(have []Schedule, want []services.AgentConfigSchedule) (map[int]*Schedule, map[uuid.UUID]bool) {
	pair := map[int]*Schedule{}
	used := map[uuid.UUID]bool{}
	for pass := range 2 {
		for i, w := range want {
			if pair[i] != nil {
				continue
			}
			for j := range have {
				h := &have[j]
				same := h.ID.String() == w.ID
				if pass == 1 {
					same = h.CronExpr == w.CronExpr && h.Instructions == w.Instructions && h.Subjects == w.Subjects
				}
				if same && !used[h.ID] {
					pair[i], used[h.ID] = h, true
					break
				}
			}
		}
	}
	return pair, used
}

// restoreSchedules makes the agent's schedules those of an old version:
// ones it no longer had are removed, ones that still exist get their old
// timing and instructions, and ones since deleted are created again,
// paused.
func (s *AgentService) restoreSchedules(ctx context.Context, c *services.Caller, a *Agent, want []services.AgentConfigSchedule) ([]string, error) {
	jobs, err := models.ListAgentCronJobs(ctx, s.pool, c.TenantID, &a.UserID)
	if err != nil {
		return nil, err
	}
	have := make([]Schedule, 0, len(jobs))
	for i := range jobs {
		have = append(have, *scheduleFromJob(&jobs[i], a.Name))
	}
	pair, used := pairSchedules(have, want)
	for i := range have {
		if !used[have[i].ID] {
			if _, err := s.UpdateSchedule(ctx, c, have[i].ID, ScheduleUpdate{Delete: true}); err != nil {
				return nil, err
			}
		}
	}
	var notes []string
	for i, w := range want {
		if h := pair[i]; h != nil {
			if h.CronExpr == w.CronExpr && h.Instructions == w.Instructions && h.Name == w.Name {
				continue
			}
			_, err := s.UpdateSchedule(ctx, c, h.ID, ScheduleUpdate{CronExpr: &w.CronExpr, Instructions: &w.Instructions, Name: &w.Name})
			if err != nil {
				return notes, err
			}
			continue
		}
		made, err := s.CreateSchedule(ctx, c, ScheduleInput{
			Agent: a.UserID.String(), Name: w.Name, CronExpr: w.CronExpr, Instructions: w.Instructions, Subjects: w.Subjects,
		})
		if err != nil {
			return notes, fmt.Errorf("re-creating schedule %q: %w", w.Name, err)
		}
		paused := true
		if _, err := s.UpdateSchedule(ctx, c, made.ID, ScheduleUpdate{Paused: &paused}); err != nil {
			return notes, err
		}
		notes = append(notes, fmt.Sprintf("Schedule %q was created again, paused. Resume it when you want it to run.", w.Name))
	}
	return notes, nil
}
