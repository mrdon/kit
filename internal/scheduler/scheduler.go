package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/agent"
	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// Scheduler runs due jobs and syncs user profiles on a schedule.
type Scheduler struct {
	pool  *pgxpool.Pool
	enc   *crypto.Encryptor
	agent *agent.Agent
	// lanes is one runner per execution pool, built from lanePolicies.
	lanes []*laneRunner
	// gate, when set, says whether this process may claim and reconcile.
	// It is false while a newer build is running (see internal/fence).
	gate interface{ Active() bool }
	// startedAt is when Start ran; zero for a scheduler that was never
	// started (tests driving it by hand). See staleCutoff.
	startedAt time.Time
	// now is the clock staleCutoff reads; nil means time.Now.
	now func() time.Time
	// recoverTenants narrows recoverStuck to some tenants. Tests only:
	// production recovers across the fleet.
	recoverTenants []uuid.UUID
}

// SetGate makes every claim and reconcile pass ask gate first. Without one
// the scheduler always runs, which is what tests want.
func (s *Scheduler) SetGate(gate interface{ Active() bool }) { s.gate = gate }

// active reports whether this process may do scheduled work right now.
func (s *Scheduler) active() bool { return s.gate == nil || s.gate.Active() }

// New creates a new Scheduler.
func New(pool *pgxpool.Pool, enc *crypto.Encryptor, a *agent.Agent) *Scheduler {
	// Buffered so Kick never blocks; if a kick is already pending, extra
	// kicks coalesce into that one run.
	s := &Scheduler{pool: pool, enc: enc, agent: a}
	for _, policy := range lanePolicies {
		s.lanes = append(s.lanes, newLaneRunner(s, policy))
	}
	// Register the baseline runners for agent + builtin task_types. Each
	// wraps Scheduler methods, so s must exist before registration.
	// Idempotent: repeat constructions in tests replace the runner
	// pointers but preserve the map keys.
	RegisterJobRunner(&agentRunner{s: s})
	RegisterJobRunner(&builtinRunner{s: s})
	// Must precede the first reconcile pass in Start, or the scheduler's
	// own rows would be retired as unregistered on startup.
	s.registerSystemTasks()
	return s
}

// Kick wakes the job loop immediately instead of waiting for the next
// poll tick. Used by decision-resolution so a resumed workflow advances
// within a second of the user tapping, not up to 60s later. Non-blocking
// — concurrent kicks coalesce into a single extra claim cycle.
func (s *Scheduler) Kick() {
	for _, lane := range s.lanes {
		select {
		case lane.kick <- struct{}{}:
		default:
		}
	}
}

// Start launches the job runner. Builtin jobs (like profile sync) are ensured
// on startup and run via the same job loop as user-created jobs.
func (s *Scheduler) Start(ctx context.Context) {
	s.startedAt = s.clock()
	s.reconcileRegistry(ctx)
	s.recoverStuck(ctx)
	for _, lane := range s.lanes {
		slog.Info("starting job lane", "lane", lane.policy.Lane,
			"max_parallel", lane.policy.MaxParallel, "poll", lane.policy.PollInterval)
		go lane.run(ctx)
	}
	go s.runRegistryReconcileLoop(ctx)
}

// recoverStuck hands back jobs left in 'running' by a process that is
// gone: a crash, or any deploy, which kills whatever was in flight. It
// runs at startup and then every recoverInterval, because a job orphaned
// by this process's predecessor only goes stale after startup has passed.
//
// A job that is really running is never taken: its scheduler refreshes
// claimed_at every heartbeatInterval, so only a claim nobody has renewed
// for models.JobStaleAfter is recovered. That holds for a sibling
// scheduler in a rolling deploy too.
func (s *Scheduler) recoverStuck(ctx context.Context) {
	if !s.active() {
		return
	}
	if n, err := models.RecoverStuckTasksForTenants(ctx, s.pool, s.recoverTenants, s.staleCutoff()); err != nil {
		slog.Warn("recovering stuck jobs", "error", err)
	} else if n > 0 {
		slog.Info("recovered stuck jobs", "count", n)
	}
}

// A process that predates job heartbeats never refreshes claimed_at, so
// the heartbeat-era cutoff (models.JobStaleAfter) would take a job such a
// process has been running for a few minutes as abandoned and run it a
// second time alongside it. That process can only be the one this one is
// replacing in a deploy, and it is gone within legacyGrace of this one
// starting; until then the pre-heartbeat cutoff applies.
const (
	legacyStaleAfter = 15 * time.Minute
	legacyGrace      = 15 * time.Minute
)

// staleCutoff is how old a 'running' claim must be before recoverStuck
// hands the row back.
func (s *Scheduler) staleCutoff() time.Duration {
	if !s.startedAt.IsZero() && s.clock().Sub(s.startedAt) < legacyGrace {
		return max(legacyStaleAfter, models.JobStaleAfter)
	}
	return models.JobStaleAfter
}

func (s *Scheduler) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// registryReconcileInterval is how often the code registry is re-converged
// with the jobs table. It is what picks up a tenant installed since startup,
// an app toggled on or off, and a task whose prerequisite changed — so it
// wants to be short enough that none of those feel stuck. Every operation in
// a pass is idempotent, so repeating it costs a handful of queries.
const registryReconcileInterval = 15 * time.Minute

// recoverInterval is how often abandoned 'running' jobs are handed back.
// One cheap UPDATE; with models.JobStaleAfter it bounds how long work
// orphaned by a restart waits to be picked up again.
const recoverInterval = time.Minute

// runRegistryReconcileLoop re-converges the registry on a ticker, and on
// a faster one hands back jobs a dead process left running.
//
// This is deliberately a plain ticker rather than a jobs row: a per-tenant
// row can only exist for a tenant the reconciler has already visited, so a
// tenant created after startup would have nothing to create its rows. It is
// also not hooked to tenant creation — internal/scheduler already imports
// internal/slack, so a hook in the OAuth handler would be an import cycle,
// and at UpsertTenant time the tenant has no users for jobs.created_by to
// reference anyway.
func (s *Scheduler) runRegistryReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(registryReconcileInterval)
	defer ticker.Stop()
	recoverTicker := time.NewTicker(recoverInterval)
	defer recoverTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcileRegistry(ctx)
		case <-recoverTicker.C:
			s.recoverStuck(ctx)
		}
	}
}

// ProcessDueTasksForTest drives one poll of every lane and waits for the
// work to finish. Production never waits; tests need a deterministic
// single-shot tick that doesn't care which lane a row landed in.
//
// Not part of the package's external API — do not call from non-test code.
func (s *Scheduler) ProcessDueTasksForTest(ctx context.Context) {
	for _, lane := range s.lanes {
		lane.claimAndDispatch(ctx, nil)
	}
	for _, lane := range s.lanes {
		lane.drain()
	}
}

// ProcessDueTasksForTenantForTest is a tenant-scoped single-tick variant
// so fixtures running in parallel against the shared Postgres don't claim
// each other's rows.
//
// Not part of the package's external API — do not call from non-test code.
func (s *Scheduler) ProcessDueTasksForTenantForTest(ctx context.Context, tenantID uuid.UUID) {
	for _, lane := range s.lanes {
		lane.claimAndDispatch(ctx, []uuid.UUID{tenantID})
	}
	for _, lane := range s.lanes {
		lane.drain()
	}
}

func (s *Scheduler) syncTenantProfiles(ctx context.Context, tenant models.Tenant) {
	slog.Info("syncing profiles", "tenant_id", tenant.ID, "tenant_name", tenant.Name, "slack_team_id", tenant.SlackTeamID)

	botToken, err := s.enc.Decrypt(tenant.BotToken)
	if err != nil {
		slog.Error("decrypting bot token for sync", "tenant_id", tenant.ID, "tenant_name", tenant.Name, "error", err)
		return
	}
	slack := kitslack.NewClient(botToken)

	// Verify the token belongs to the expected workspace
	actualTeamID, botUserID, err := slack.AuthTest(ctx)
	if err != nil {
		slog.Error("auth.test failed for sync", "tenant_id", tenant.ID, "tenant_name", tenant.Name, "error", err)
		return
	}
	if actualTeamID != tenant.SlackTeamID {
		slog.Error("bot token team mismatch",
			"tenant_id", tenant.ID, "tenant_name", tenant.Name,
			"expected_team", tenant.SlackTeamID, "actual_team", actualTeamID)
		return
	}
	slog.Info("token verified", "tenant_id", tenant.ID, "tenant_name", tenant.Name, "bot_user_id", botUserID)

	// Fetch all workspace members in bulk (1-2 API calls vs N per-user calls)
	slackUsers, err := slack.ListAllUsers(ctx)
	if err != nil {
		slog.Error("listing slack users", "tenant_id", tenant.ID, "tenant_name", tenant.Name, "error", err)
		return
	}

	// Index by Slack user ID for fast lookup
	slackByID := make(map[string]*kitslack.UserInfo, len(slackUsers))
	for i := range slackUsers {
		slackByID[slackUsers[i].SlackUserID] = &slackUsers[i]
	}

	dbUsers, err := models.ListUsersByTenant(ctx, s.pool, tenant.ID)
	if err != nil {
		slog.Error("listing db users for sync", "tenant_id", tenant.ID, "error", err)
		return
	}

	slog.Info("syncing user profiles", "tenant_id", tenant.ID, "tenant_name", tenant.Name,
		"slack_users", len(slackUsers), "db_users", len(dbUsers))

	var synced, skipped int
	for _, user := range dbUsers {
		// A named agent has no Slack profile; its name is set in Kit.
		if user.IsAgent {
			continue
		}
		info, ok := slackByID[user.SlackUserID]
		if !ok {
			skipped++
			continue
		}
		if err := models.UpdateUserProfile(ctx, s.pool, tenant.ID, user.ID, info.DisplayName, info.Timezone); err != nil {
			slog.Warn("updating user profile", "user_id", user.ID, "error", err)
			continue
		}
		synced++
	}

	slog.Info("profile sync complete", "tenant_id", tenant.ID, "tenant_name", tenant.Name,
		"synced", synced, "skipped", skipped)
}
