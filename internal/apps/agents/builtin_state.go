package agents

// Whether a built-in agent's work is switched on, and switching it. The
// console shows this on the agent's page so an admin need not type the
// tool calls add_builtin_agent tells them about. What "on" means is the
// owning app's: a setting of the events app for the Copywriter, a
// schedule over the mailboxes for Inbox Triage.

import (
	"context"
	"errors"
	"fmt"

	"github.com/mrdon/kit/internal/apps/agents/agenthooks"
	"github.com/mrdon/kit/internal/services"
)

// BuiltinState is a built-in agent's switch as the console shows it.
type BuiltinState struct {
	Kind    string
	Summary string
	On      bool
	Detail  string
	// Legacy is what the path this agent replaces is doing right now.
	Legacy string
	// NeedsRole is true when switching on takes a role.
	NeedsRole bool
	// CanSwitch is false for a kind this build no longer knows.
	CanSwitch bool
}

// BuiltinState returns the switch of a built-in agent, or nil for an
// agent that is not one. Admin only.
func (s *AgentService) BuiltinState(ctx context.Context, c *services.Caller, ref string) (*BuiltinState, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return nil, err
	}
	if a.BuiltinKind == "" {
		return nil, nil //nolint:nilnil // not a built-in
	}
	b, ok := agenthooks.BuiltinByKind(a.BuiltinKind)
	if !ok {
		return &BuiltinState{Kind: a.BuiltinKind, Detail: "This kind of built-in is not part of this version of Kit."}, nil
	}
	st := &BuiltinState{Kind: b.Kind, Summary: b.Summary, NeedsRole: b.NeedsRole && b.Switch != nil,
		CanSwitch: b.Switch != nil || b.Schedule != nil}
	if b.Status != nil {
		hs, err := b.Status(ctx, c.TenantID, a.UserID)
		if err != nil {
			return nil, err
		}
		st.On, st.Detail, st.Legacy = hs.On, hs.Detail, hs.Legacy
	}
	if b.Schedule != nil {
		// On is this agent's own schedule, not the workspace's.
		sched, err := s.builtinSchedule(ctx, c, a, b.Schedule)
		if err != nil {
			return nil, err
		}
		st.On = sched != nil && !sched.Paused && a.Enabled
		switch {
		case sched == nil:
			st.Detail = "Off: it has no schedule yet. " + st.Detail
		case sched.Paused:
			st.Detail = "Off: its schedule is paused. " + st.Detail
		case !a.Enabled:
			st.Detail = "Off: the agent is disabled. " + st.Detail
		default:
			st.Detail = fmt.Sprintf("On: runs at %s (%s). %s", sched.CronExpr, sched.Timezone, st.Detail)
		}
	}
	return st, nil
}

// builtinSchedule finds the agent's schedule over a built-in's subjects.
func (s *AgentService) builtinSchedule(ctx context.Context, c *services.Caller, a *Agent, want *agenthooks.BuiltinSchedule) (*Schedule, error) {
	scheds, err := s.ListSchedules(ctx, c, a.UserID.String())
	if err != nil {
		return nil, err
	}
	for i := range scheds {
		if scheds[i].Subjects == want.Subjects {
			return &scheds[i], nil
		}
	}
	return nil, nil //nolint:nilnil // none yet
}

// SwitchBuiltin turns a built-in agent's work on or off. It is the same
// operation as the tools NextStep names: the owning app's own switch for
// a setting, schedule_agent and update_agent_schedule for a schedule.
// Admin only.
func (s *AgentService) SwitchBuiltin(ctx context.Context, c *services.Caller, ref string, on bool, role string) (string, error) {
	a, err := s.resolveForAdmin(ctx, c, ref)
	if err != nil {
		return "", err
	}
	b, ok := agenthooks.BuiltinByKind(a.BuiltinKind)
	if a.BuiltinKind == "" || !ok {
		return "", fmt.Errorf("%w: %s is not a built-in agent with a switch", ErrInvalid, a.Name)
	}
	switch {
	case b.Switch != nil:
		return b.Switch(ctx, c, agenthooks.BuiltinSwitch{AgentUserID: a.UserID, AgentName: a.Name, On: on, Role: role})
	case b.Schedule != nil:
		return s.switchBuiltinSchedule(ctx, c, a, b.Schedule, on)
	}
	return "", fmt.Errorf("%w: %s has no switch", ErrInvalid, b.Name)
}

func (s *AgentService) switchBuiltinSchedule(ctx context.Context, c *services.Caller, a *Agent, want *agenthooks.BuiltinSchedule, on bool) (string, error) {
	sched, err := s.builtinSchedule(ctx, c, a, want)
	if err != nil {
		return "", err
	}
	switch {
	case sched == nil && !on:
		return a.Name + " has no schedule to turn off.", nil
	case sched == nil:
		_, err := s.CreateSchedule(ctx, c, ScheduleInput{
			Agent: a.UserID.String(), Name: want.Name, CronExpr: want.CronExpr,
			Instructions: want.Instructions, Subjects: want.Subjects,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s is on: scheduled at %s.", a.Name, want.CronExpr), nil
	case sched.Paused == !on:
		return a.Name + " was already " + onOffWord(on) + ".", nil
	}
	paused := !on
	if _, err := s.UpdateSchedule(ctx, c, sched.ID, ScheduleUpdate{Paused: &paused}); err != nil {
		return "", err
	}
	return a.Name + " is " + onOffWord(on) + ".", nil
}

func onOffWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// ErrInvalid marks a request that cannot be carried out as asked.
var ErrInvalid = errors.New("invalid request")
