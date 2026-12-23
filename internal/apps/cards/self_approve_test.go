package cards_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/cards"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
	"github.com/mrdon/kit/internal/tools"
)

const plainTool = "test_plain_post"

// plainFixture is a gated fixture whose resolved cards run a tool that is
// PolicyAllow by default, like post_to_channel. ran counts its runs.
func plainFixture(t *testing.T) (f *gatedFixture, call func(*models.Policy, map[string]any) tools.ExecResult, ran *int) {
	t.Helper()
	f, ran = newFixture(t), new(int)
	f.svc.ConfigureToolExecutor(func(context.Context, *services.Caller, uuid.UUID, uuid.UUID, string, json.RawMessage) (string, bool, error) {
		*ran++
		return "posted", false, nil
	})
	tenant, err := models.GetTenantByID(f.ctx, f.pool, f.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	user, err := models.GetUserByID(f.ctx, f.pool, f.tenantID, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(f.ctx, f.caller, false)
	reg.Register(tools.Def{
		Name:    plainTool,
		Schema:  map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		Handler: func(*tools.ExecContext, json.RawMessage) (string, error) { *ran++; return "posted", nil },
	})
	return f, func(p *models.Policy, args map[string]any) tools.ExecResult {
		res, err := reg.ExecuteWithResult(&tools.ExecContext{Ctx: f.ctx, Pool: f.pool, Tenant: tenant, User: user, JobPolicy: p}, plainTool, makeArgs(t, args))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}, ran
}

// A card minted because the call asked for approval, or a policy demanded
// it, is a person's to answer even though its tool is not PolicyGate.
func TestAgentCannotApproveAnyGateCard(t *testing.T) {
	for name, c := range map[string]struct {
		policy *models.Policy
		args   map[string]any
	}{
		"force_gate":       {&models.Policy{ForceGate: []string{plainTool}}, map[string]any{"text": "x"}},
		"require_approval": {nil, map[string]any{"text": "x", services.RequireApprovalField: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f, call, ran := plainFixture(t)
			res := call(c.policy, c.args)
			if !res.Halted {
				t.Fatalf("call was not gated: %q", res.Output)
			}
			id := parseCardIDFromHalted(t, res.Output)
			for _, opt := range []string{"approve", ""} {
				if _, err := f.svc.ResolveDecisionFromAgent(f.ctx, f.caller, id, opt, nil, &stubDM{}); !errors.Is(err, cards.ErrGatedResolveFromAgent) {
					t.Fatalf("option %q: err = %v, want ErrGatedResolveFromAgent", opt, err)
				}
			}
			if *ran != 0 {
				t.Fatal("the tool ran on the model's own approval")
			}
			if _, err := f.svc.ResolveDecision(f.ctx, f.caller, id, "approve", &stubDM{}); err != nil || *ran != 1 {
				t.Fatalf("a person's approval: err = %v, ran = %d, want one run", err, *ran)
			}
		})
	}
}

// Declining is always safe, so chat can still do it.
func TestAgentCanSkipAGateCard(t *testing.T) {
	f, call, ran := plainFixture(t)
	res := call(&models.Policy{ForceGate: []string{plainTool}}, map[string]any{"text": "x"})
	if _, err := f.svc.ResolveDecisionFromAgent(f.ctx, f.caller, parseCardIDFromHalted(t, res.Output), "skip", nil, &stubDM{}); err != nil || *ran != 0 {
		t.Fatalf("skip: err = %v, ran = %d", err, *ran)
	}
}

// A run can't get round its policy by writing its own card for a tool and
// resolving that.
func TestPolicyHoldsForACardTheRunWrote(t *testing.T) {
	none := []string{}
	for name, c := range map[string]struct {
		policy *models.Policy
		ok     bool
	}{
		"no policy":   {nil, true},
		"force_gate":  {&models.Policy{ForceGate: []string{plainTool}}, false},
		"not allowed": {&models.Policy{AllowedTools: &none}, false},
		"pinned":      {&models.Policy{PinnedArgs: map[string]map[string]any{plainTool: {"text": "fixed"}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, ran := plainFixture(t)
			card, err := f.svc.CreateDecision(f.ctx, f.caller, cards.CardCreateInput{
				Title: "own card",
				Decision: &cards.DecisionCreateInput{Options: []cards.DecisionOption{
					{OptionID: "go", Label: "Go", ToolName: plainTool, ToolArguments: makeArgs(t, map[string]any{"text": "x"})},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.svc.ResolveDecisionFromAgent(f.ctx, f.caller, card.ID, "go", c.policy, &stubDM{})
			if c.ok && (err != nil || *ran != 1) {
				t.Fatalf("err = %v, ran = %d, want it to run", err, *ran)
			}
			if !c.ok && (!errors.Is(err, cards.ErrGatedResolveFromAgent) || *ran != 0) {
				t.Fatalf("err = %v, ran = %d, want a refusal", err, *ran)
			}
		})
	}
}
