package agents_test

// The workspace scenarios against the in-process fake sandbox, and the
// R2 acceptance scenario once more against a real runner with bubblewrap.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/apps/agents"
	"github.com/mrdon/kit/internal/apps/agents/sandboxfake"
	"github.com/mrdon/kit/internal/sandbox/sandboxtest"
	"github.com/mrdon/kit/internal/services"
)

func fake(t *testing.T, _ *pgxpool.Pool, _ *services.Caller) agents.SandboxUnderTest {
	f := sandboxfake.New(t)
	return agents.SandboxUnderTest{
		Sandbox: f,
		Opened:  func() int { return len(f.Opened()) },
		Live:    f.Live,
		Blip: func() {
			f.Blip(400 * time.Millisecond)
			time.AfterFunc(600*time.Millisecond, func() { f.Blip(0) })
		},
		Vanish:       f.Vanish,
		LoseSessions: f.Vanish,
		Redeploy: func(crash bool) agents.Sandbox {
			if crash {
				f.Crash()
			}
			return f // the fake stands for the runner, which a deploy leaves alone
		},
		Release: f.Release,
	}
}

func offlineFake(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) agents.SandboxUnderTest {
	sut := fake(t, pool, admin)
	sut.Sandbox.(*sandboxfake.Sandbox).Offline = true
	return sut
}

// realRunner starts Kit's runner service and a real kit-runner with
// bubblewrap for the tenant. It skips the test, saying so, on a machine
// with no working bubblewrap.
func realRunner(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) agents.SandboxUnderTest {
	st := sandboxtest.Start(t, pool, admin)
	t.Logf("RAN AGAINST A REAL RUNNER: bubblewrap sandbox, presence via Redis: %v", st.Redis)
	return underTest(t, pool, admin, st)
}

func underTest(t *testing.T, pool *pgxpool.Pool, admin *services.Caller, st *sandboxtest.Stack) agents.SandboxUnderTest {
	count := func(where string) func() int {
		return func() int {
			var n int
			err := pool.QueryRow(context.Background(),
				`SELECT count(*) FROM sandbox_sessions WHERE tenant_id = $1 AND run_id IS NOT NULL`+where,
				admin.TenantID).Scan(&n)
			if err != nil {
				t.Fatalf("counting sandbox sessions: %v", err)
			}
			return n
		}
	}
	return agents.SandboxUnderTest{
		Sandbox: st.Sandbox, Opened: count(""), Live: count(" AND status = 'open'"),
		Blip: st.Cut, Vanish: st.StopRunner, LoseSessions: st.Runner.DropSessions,
		Redeploy: st.Redeploy, Release: st.ReleaseHalted,
	}
}

// quickRunner is realRunner with the R3 timings shortened: a grace period
// and an owner lease of well under a second, so the scenarios that wait
// them out stay fast.
func quickRunner(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) agents.SandboxUnderTest {
	st := sandboxtest.StartWith(t, pool, admin, sandboxtest.Options{
		Grace: 600 * time.Millisecond, LeaseTTL: 600 * time.Millisecond, ReattachWait: 10 * time.Second,
	})
	t.Logf("RAN AGAINST A REAL RUNNER: bubblewrap sandbox, presence via Redis: %v", st.Redis)
	return underTest(t, pool, admin, st)
}

func TestWorkspace_KeptFileSurvivesToTheNextRun_Fake(t *testing.T) {
	agents.ScenarioKeptFiles(t, fake)
}

func TestWorkspace_KeptFileSurvivesToTheNextRun_RealRunner(t *testing.T) {
	agents.ScenarioKeptFiles(t, realRunner)
}

func TestWorkspace_LazyOnePerRunAndClosedOnEveryExit_Fake(t *testing.T) {
	agents.ScenarioLazyAndClosedOnEveryExit(t, fake)
}

func TestWorkspace_LazyOnePerRunAndClosedOnEveryExit_RealRunner(t *testing.T) {
	agents.ScenarioLazyAndClosedOnEveryExit(t, realRunner)
}

func TestWorkspace_GateHaltSavesClosesAndResumeRehydrates_Fake(t *testing.T) {
	agents.ScenarioGateHalt(t, fake)
}

func TestWorkspace_GateHaltSavesClosesAndResumeRehydrates_RealRunner(t *testing.T) {
	agents.ScenarioGateHalt(t, realRunner)
}

func TestWorkspace_NoRunnerOnlineFailsFastAndBlocksTheTask(t *testing.T) {
	agents.ScenarioNoRunner(t, offlineFake)
}

// With no sandbox wired at all (a Kit with the feature unconfigured) the
// answer is the same: nothing runs on Kit's own machine.
func TestWorkspace_NoSandboxConfiguredFailsTheSameWay(t *testing.T) {
	agents.ScenarioNoRunner(t, nil)
}

func TestWorkspace_BashTimeoutAndOutputCap_Fake(t *testing.T) {
	agents.ScenarioBashOutput(t, fake)
}

func TestWorkspace_BashTimeoutAndOutputCap_RealRunner(t *testing.T) {
	agents.ScenarioBashOutput(t, realRunner)
}

func TestWorkspace_KeepOverflowSavesWhatWasListed_Fake(t *testing.T) {
	agents.ScenarioKeepOverflow(t, fake)
}

func TestWorkspace_KeepOverflowSavesWhatWasListed_RealRunner(t *testing.T) {
	agents.ScenarioKeepOverflow(t, realRunner)
}

func TestWorkspace_RunAboutOnePersonHasOnlyTheirFiles_Fake(t *testing.T) {
	agents.ScenarioSubjectRunFiles(t, fake)
}

func TestWorkspace_RunAboutOnePersonHasOnlyTheirFiles_RealRunner(t *testing.T) {
	agents.ScenarioSubjectRunFiles(t, realRunner)
}

func TestWorkspace_FinishIsHeldAfterAFailedWorkspaceCall_Fake(t *testing.T) {
	agents.ScenarioFinishHeldAfterFailedWorkspaceCall(t, fake)
}

func TestWorkspace_FinishIsHeldAfterAFailedWorkspaceCall_RealRunner(t *testing.T) {
	agents.ScenarioFinishHeldAfterFailedWorkspaceCall(t, realRunner)
}

// realRunnerWithLimits is realRunner with per-session limits required:
// every command runs in a systemd user scope with memory, task and CPU
// caps, as a production runner does. The other real-runner tests run
// with limits off. It skips, saying so, where user scopes are not
// available.
func realRunnerWithLimits(t *testing.T, pool *pgxpool.Pool, admin *services.Caller) agents.SandboxUnderTest {
	st := sandboxtest.StartWith(t, pool, admin, sandboxtest.Options{Limits: true})
	t.Logf("RAN AGAINST A REAL RUNNER WITH LIMITS REQUIRED: bubblewrap in systemd user scopes, presence via Redis: %v", st.Redis)
	return underTest(t, pool, admin, st)
}

func TestWorkspace_KeptFileSurvivesToTheNextRun_RealRunnerWithLimits(t *testing.T) {
	agents.ScenarioKeptFiles(t, realRunnerWithLimits)
}

func TestResume_ConnectionDropMidCommandRunsItOnce_Fake(t *testing.T) {
	agents.ScenarioDropMidCommand(t, fake)
}

func TestResume_ConnectionDropMidCommandRunsItOnce_RealRunner(t *testing.T) {
	agents.ScenarioDropMidCommand(t, quickRunner)
}

func TestResume_RunnerGonePastGraceIsTheLostSandboxPath_Fake(t *testing.T) {
	agents.ScenarioRunnerGone(t, fake)
}

func TestResume_RunnerGonePastGraceIsTheLostSandboxPath_RealRunner(t *testing.T) {
	agents.ScenarioRunnerGone(t, quickRunner)
}

func TestResume_ShutdownSavesKeepAndTheNextProcessCarriesOn_Fake(t *testing.T) {
	agents.ScenarioShutdownAndResume(t, fake)
}

func TestResume_ShutdownSavesKeepAndTheNextProcessCarriesOn_RealRunner(t *testing.T) {
	agents.ScenarioShutdownAndResume(t, quickRunner)
}

func TestResume_KitKilledMidCommandResumesWithoutRunningItTwice_Fake(t *testing.T) {
	agents.ScenarioCrashAndResume(t, fake)
}

func TestResume_KitKilledMidCommandResumesWithoutRunningItTwice_RealRunner(t *testing.T) {
	agents.ScenarioCrashAndResume(t, quickRunner)
}

func TestResume_KilledWithACallOutsideTheSandboxEndsCleanly_Fake(t *testing.T) {
	agents.ScenarioCrashUnsafeEndsCleanly(t, fake)
}

func TestResume_KilledWithACallOutsideTheSandboxEndsCleanly_RealRunner(t *testing.T) {
	agents.ScenarioCrashUnsafeEndsCleanly(t, quickRunner)
}

func TestResume_SandboxGoneGetsAFreshOneAndIsTold_Fake(t *testing.T) {
	agents.ScenarioCrashSandboxGone(t, fake)
}

func TestResume_SandboxGoneGetsAFreshOneAndIsTold_RealRunner(t *testing.T) {
	agents.ScenarioCrashSandboxGone(t, quickRunner)
}

func TestResume_UnreadableLastTurnEndsTheRunAndSavesItsFiles_Fake(t *testing.T) {
	agents.ScenarioCrashCorruptTurnEndsCleanly(t, fake)
}

func TestSubagent_SharesTheSandboxAndTheSubjectLimitsAndHidesItsTranscript_Fake(t *testing.T) {
	agents.ScenarioSubagentSubject(t, fake)
}

func TestSubagent_ResumedParentRunsTheSubagentAgainFromScratch_Fake(t *testing.T) {
	agents.ScenarioSubagentResume(t, fake)
}

func TestSaveTo_ReadToolResultGoesToTheWorkspaceNotTheModel_Fake(t *testing.T) {
	agents.ScenarioSaveTo(t, fake)
}
