package agents_test

// Library scripts (R4) against the in-process fake sandbox, and the core
// scenarios once more against a real runner with bubblewrap.

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/sandbox/sandboxtest"
	"github.com/mrdon/kit/internal/services"
)

// realRunnerAll is realRunner counting every sandbox session of the
// tenant, with or without an agent run behind it: a script run outside
// an agent run opens a session of its own.
func realRunnerAll(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) agents.SandboxUnderTest {
	st := sandboxtest.Start(t, pool, admin)
	t.Logf("RAN AGAINST A REAL RUNNER: bubblewrap sandbox, presence via Redis: %v", st.Redis)
	count := func(where string) func() int {
		return func() int {
			var n int
			err := pool.QueryRow(context.Background(),
				`SELECT count(*) FROM sandbox_sessions WHERE tenant_id = $1`+where, admin.TenantID).Scan(&n)
			if err != nil {
				t.Fatalf("counting sandbox sessions: %v", err)
			}
			return n
		}
	}
	return agents.SandboxUnderTest{Sandbox: st.Sandbox, Opened: count(""), Live: count(" AND status = 'open'")}
}

func TestScripts_ScheduledScriptRunsWithNoModelCall_Fake(t *testing.T) {
	agents.ScenarioScheduledScript(t, fake)
}

func TestScripts_ScheduledScriptRunsWithNoModelCall_RealRunner(t *testing.T) {
	agents.ScenarioScheduledScript(t, realRunnerAll)
}

func TestScripts_AgentRunListsReadsAndRunsInItsSandbox_Fake(t *testing.T) {
	agents.ScenarioAgentRun(t, fake)
}

func TestScripts_AgentRunListsReadsAndRunsInItsSandbox_RealRunner(t *testing.T) {
	agents.ScenarioAgentRun(t, realRunnerAll)
}

func TestScripts_NoRunnerOnlineFailsFastAndIsRecorded(t *testing.T) {
	agents.ScenarioScriptNoRunner(t, fake, offlineFake)
}

func TestScripts_NoSandboxConfiguredFailsTheSameWay(t *testing.T) {
	agents.ScenarioScriptNoRunner(t, fake, nil)
}

func TestScripts_RunOnlyTheApprovedPinnedVersion(t *testing.T) {
	agents.ScenarioDraftsAndPins(t, fake)
}

func TestScripts_ThreeFailuresInARowAlertOnce(t *testing.T) {
	agents.ScenarioFailuresAlertOnce(t, fake)
}

func TestScripts_ScheduledOutputIsRoutedAsItsOwnerAndQuoted(t *testing.T) {
	agents.ScenarioOutputRouting(t, fake)
}

func TestScripts_MemoryOutputIsNeverAStandingInstruction(t *testing.T) {
	agents.ScenarioScriptMemoryNeverFeedback(t, fake)
}

func TestScripts_JobsAndAgentSchedulesKeepTheirOwnRules(t *testing.T) {
	agents.ScenarioScriptJobsBesideAgentSchedules(t, fake)
}

func TestScripts_DeferralAtTheScriptCapLeavesTheLanesFree(t *testing.T) {
	agents.ScenarioDeferralBesideTheLaneCap(t, fake)
}

func TestScripts_ArgsAreValidatedBeforeAnythingRuns(t *testing.T) {
	agents.ScenarioArgs(t, fake)
}

func TestScripts_ScopeAndTenantIsolation(t *testing.T) {
	agents.ScenarioScopeRules(t, fake)
}

func TestScripts_ApprovalOnlyByAPersonThroughKitsOwnCard(t *testing.T) {
	agents.ScenarioApprovalRules(t, fake)
}

func TestScripts_ApprovalNeedsARunnerAndShowsAFailedSample(t *testing.T) {
	agents.ScenarioApprovalNeedsARunner(t, fake, offlineFake)
}

func TestScripts_SubjectDataStaysOutOfTheRunLog(t *testing.T) {
	agents.ScenarioSubjectStaysOut(t, fake)
}

func TestScripts_HiddenTextIsRefusedAtSave(t *testing.T) {
	agents.ScenarioNothingHidden(t, fake)
}

func TestScripts_ApprovalCardShowsEverythingOrIsNotMade(t *testing.T) {
	agents.ScenarioCardShowsEverything(t, fake)
}

func TestScripts_ApprovalCardIsRewrittenAndComparedAtResolve(t *testing.T) {
	agents.ScenarioCardIsCheckedAgain(t, fake)
}

func TestScripts_EveryoneScopesAndAgentDraftsNeedAnAdmin(t *testing.T) {
	agents.ScenarioReviewRules(t, fake)
}

func TestScripts_SchedulingNeedsTheOwnersConfirmedCard(t *testing.T) {
	agents.ScenarioScheduleGate(t, fake)
}

func TestScripts_BusyWorkspaceDefersScheduledRunsWithoutFailing(t *testing.T) {
	agents.ScenarioBusyDefers(t, fake)
}

func TestScripts_APanicUnderARunClosesItsRow(t *testing.T) {
	agents.ScenarioPanicEndsTheRun(t, fake)
}
