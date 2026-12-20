// Package models: job_runtime.go holds the scheduler-facing half of the jobs
// table — claiming due rows, recovering rows a crashed scheduler left behind,
// and the post-run bookkeeping. job.go owns creation, lookup, and listing;
// job_registry.go owns convergence of code-registered rows.
//
// The shared column list and row scanner live here because every query in all
// three files needs them, and the list was previously copy-pasted seven times.
package models

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// jobColumns is the canonical select/returning list for a jobs row, in the
// order scanJob expects. jobColumnsT is the same list under the `t` alias
// used by queries that join or update-with-returning.
const jobColumns = `id, tenant_id, created_by, description, cron_expr, timezone, ` +
	`channel_id, run_once, job_type, status, next_run_at, last_run_at, last_error, ` +
	`config, resume_session_id, model, skill_id, created_at, builtin_key, lane, claimed_at, ` +
	`claim_token, recovered_at`

const jobColumnsT = `t.id, t.tenant_id, t.created_by, t.description, t.cron_expr, t.timezone, ` +
	`t.channel_id, t.run_once, t.job_type, t.status, t.next_run_at, t.last_run_at, t.last_error, ` +
	`t.config, t.resume_session_id, t.model, t.skill_id, t.created_at, t.builtin_key, t.lane, t.claimed_at, ` +
	`t.claim_token, t.recovered_at`

// claimedJobColumns is jobColumnsT for the claiming UPDATE, which takes
// the resume marker off the row as it claims it and hands the runner the
// value it took. Read and cleared in one statement, a card answered a
// moment later (even one in the same session) sets a marker nothing is
// about to clear.
var claimedJobColumns = strings.Replace(jobColumnsT, "t.resume_session_id", "c.resume_session_id", 1)

// jobScanner is satisfied by both pgx.Row and pgx.Rows.
type jobScanner interface {
	Scan(dest ...any) error
}

// scanJob reads one row selected with jobColumns.
func scanJob(s jobScanner) (Job, error) {
	var t Job
	err := s.Scan(&t.ID, &t.TenantID, &t.CreatedBy, &t.Description, &t.CronExpr,
		&t.Timezone, &t.ChannelID, &t.RunOnce, &t.JobType, &t.Status, &t.NextRunAt,
		&t.LastRunAt, &t.LastError, &t.Config, &t.ResumeSessionID, &t.Model,
		&t.SkillID, &t.CreatedAt, &t.BuiltinKey, &t.Lane, &t.ClaimedAt,
		&t.ClaimToken, &t.RecoveredAt)
	return t, err
}

// collectJobs drains a rows cursor selected with jobColumns. Closes rows.
func collectJobs(rows pgx.Rows) ([]Job, error) {
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		t, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning job: %w", err)
		}
		jobs = append(jobs, t)
	}
	return jobs, rows.Err()
}

// ClaimDueTasks atomically claims up to `limit` active jobs in one lane
// whose next_run_at has passed. Claim = flip status from 'active' to
// 'running' under SELECT FOR UPDATE SKIP LOCKED, so multiple scheduler
// instances (e.g. during a rolling deploy) never pick up the same job.
//
// The lane filter is what keeps a slow agent run from starving a due
// calendar sync: each lane claims from its own queue, so a full agent lane
// is invisible to the function lane.
//
// perTenant, when above zero, caps how many of the lane's jobs one tenant
// may have running at once, counting the ones already running. Due rows
// are then taken from the tenants with the least in flight first, so one
// tenant with a long queue can't hold every slot while another waits.
// Zero means no cap and plain oldest-first order.
//
// After the returned jobs finish, the caller must set status to
// 'completed' (one-time) or back to 'active' with a new next_run_at
// (recurring) — see CompleteTask / UpdateJobAfterRun.
func ClaimDueTasks(ctx context.Context, pool *pgxpool.Pool, lane JobLane, limit, perTenant int) ([]Job, error) {
	return claimDue(ctx, pool, nil, lane, limit, perTenant)
}

// ClaimDueTasksForTenant is a tenant-scoped claim variant used by tests
// so parallel-running fixtures don't steal each other's due rows.
// Production code should always call ClaimDueTasks.
func ClaimDueTasksForTenant(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, lane JobLane, limit int) ([]Job, error) {
	return claimDue(ctx, pool, []uuid.UUID{tenantID}, lane, limit, 0)
}

// ClaimDueTasksForTenants is ClaimDueTasks narrowed to some tenants, for
// tests of the per-tenant cap that need more than one tenant in play
// without claiming another package's fixtures.
func ClaimDueTasksForTenants(ctx context.Context, pool *pgxpool.Pool, tenantIDs []uuid.UUID, lane JobLane, limit, perTenant int) ([]Job, error) {
	if len(tenantIDs) == 0 {
		return nil, nil
	}
	return claimDue(ctx, pool, tenantIDs, lane, limit, perTenant)
}

// claimDue is the one claim query. tenantIDs nil means every tenant.
//
// With a per-tenant cap the claim reads how many jobs each tenant has
// running and then adds to it, so two schedulers claiming at the same
// moment (a rolling deploy) could each fill the same tenant's last slot.
// A transaction-scoped advisory lock per lane makes capped claims take
// turns; an uncapped claim needs no such lock, SKIP LOCKED is enough.
func claimDue(ctx context.Context, pool *pgxpool.Pool, tenantIDs []uuid.UUID, lane JobLane, limit, perTenant int) ([]Job, error) {
	if limit <= 0 {
		return nil, nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("claiming due jobs in lane %q: %w", lane, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if perTenant > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('kit.jobs.claim.' || $1::text))`, string(lane)); err != nil {
			return nil, fmt.Errorf("locking lane %q for claim: %w", lane, err)
		}
	}
	rows, err := tx.Query(ctx, `
		WITH running AS (
			SELECT tenant_id, count(*) AS n FROM jobs
			WHERE lane = $1 AND status = $3
			  AND ($6::uuid[] IS NULL OR tenant_id = ANY($6))
			  AND COALESCE(claimed_at, last_run_at, created_at) > now() - $7::interval
			GROUP BY tenant_id
		),
		due AS (
			SELECT j.id, j.next_run_at,
				COALESCE(r.n, 0) + row_number() OVER (PARTITION BY j.tenant_id ORDER BY j.next_run_at, j.id) AS slot
			FROM jobs j
			LEFT JOIN running r ON r.tenant_id = j.tenant_id
			WHERE j.lane = $1 AND j.status = $2 AND j.next_run_at <= now()
			  AND ($6::uuid[] IS NULL OR j.tenant_id = ANY($6))
		),
		picked AS (
			SELECT id FROM due
			WHERE $5::int <= 0 OR slot <= $5::int
			ORDER BY CASE WHEN $5::int > 0 THEN slot ELSE 0 END, next_run_at, id
			LIMIT $4
		),
		claimed AS (
			SELECT j.id, j.resume_session_id FROM jobs j
			JOIN picked p ON p.id = j.id
			WHERE j.status = $2
			FOR UPDATE OF j SKIP LOCKED
		)
		UPDATE jobs t
		SET status = $3, claimed_at = now(), claim_token = gen_random_uuid(), requeue_pending = false, resume_session_id = NULL
		FROM claimed c
		WHERE t.id = c.id
		RETURNING `+claimedJobColumns,
		lane, JobStatusActive, JobStatusRunning, limit, perTenant, tenantIDs, JobStaleAfter.String())
	if err != nil {
		return nil, fmt.Errorf("claiming due jobs in lane %q: %w", lane, err)
	}
	jobs, err := collectJobs(rows)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("claiming due jobs in lane %q: %w", lane, err)
	}
	return jobs, nil
}

// JobStaleAfter is how long a 'running' job may go without a heartbeat
// before it is taken for abandoned: its process died (every deploy kills
// what is in flight) and nothing will ever finish it. A scheduler
// refreshes claimed_at on the jobs it is running far more often than this
// (HeartbeatJob), so a row this stale has nobody behind it. Such a row
// stops counting toward a tenant's share of its lane at once, and
// RecoverStuckTasks hands it back.
//
// A variable so tests can shorten it.
var JobStaleAfter = 5 * time.Minute

// HeartbeatJob records that a claimed job is still being run, by
// refreshing claimed_at. It touches only a row that is still 'running'
// under this claim, and reports whether it did: false means the claim is
// gone (the row was recovered, re-claimed or finished by someone else)
// and whoever is still running the job must stop.
func HeartbeatJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE jobs SET claimed_at = now()
		WHERE tenant_id = $1 AND id = $2 AND status = $3
		  AND claim_token IS NOT DISTINCT FROM $4
	`, tenantID, jobID, JobStatusRunning, claim)
	if err != nil {
		return false, fmt.Errorf("heartbeating job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecoverStuckTasks resets any job stuck in 'running' older than the
// cutoff back to 'active' so another scheduler can re-claim it. Runs at
// scheduler startup to handle crashes where a previous run didn't reach
// CompleteTask / UpdateJobAfterRun.
//
// Age is COALESCE(claimed_at, last_run_at, created_at), not last_run_at
// alone. A row that has never completed has last_run_at NULL, so the old
// predicate treated every freshly-created registry row as infinitely stale
// and reset it the instant a sibling scheduler claimed it. created_at is
// NOT NULL, so the coalesce always has a floor.
//
// The claim is dropped with the status (so whatever still holds it can no
// longer heartbeat or complete the row) and recovered_at records that the
// row was abandoned rather than finished.
func RecoverStuckTasks(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration) (int64, error) {
	return RecoverStuckTasksForTenants(ctx, pool, nil, olderThan)
}

// RecoverStuckTasksForTenants is RecoverStuckTasks narrowed to some
// tenants; nil means all of them. Tests with a short cutoff use it so
// they don't take other packages' running fixtures for abandoned.
func RecoverStuckTasksForTenants(ctx context.Context, pool *pgxpool.Pool, tenantIDs []uuid.UUID, olderThan time.Duration) (int64, error) {
	cmd, err := pool.Exec(ctx, `
		UPDATE jobs SET status = $1, claimed_at = NULL, claim_token = NULL, recovered_at = now()
		WHERE status = $2
		  AND ($4::uuid[] IS NULL OR tenant_id = ANY($4))
		  AND COALESCE(claimed_at, last_run_at, created_at) < now() - $3::interval
	`, JobStatusActive, JobStatusRunning, olderThan.String(), tenantIDs)
	if err != nil {
		return 0, fmt.Errorf("recovering stuck jobs: %w", err)
	}
	return cmd.RowsAffected(), nil
}

// JobRelease is what a post-run write did to the row.
type JobRelease struct {
	// Applied is false when the write touched nothing: the claim it was
	// made under no longer owns the row, so the bookkeeping is somebody
	// else's.
	Applied bool
	// Requeued is true when the row went straight back to due-now because
	// a resume was asked for while it ran (RequeueJobForResumeTx). The
	// caller should kick the scheduler.
	Requeued bool
}

// claimFence is the WHERE clause every post-run write ends with. $1 is
// the tenant, $2 the job and $3 the claim token.
//
// With a token, the write lands only while the row is still 'running'
// under that claim: a run whose claim was recovered and taken by another
// scheduler cannot overwrite the row the new claim owns. Without one (a
// job run by hand through RunJobNow, which claims nothing) the write
// lands unless a claim is in flight, whose own completion will do the
// bookkeeping.
const claimFence = ` tenant_id = $1 AND id = $2 AND (
		($3::uuid IS NOT NULL AND status = 'running' AND claim_token = $3)
		OR ($3::uuid IS NULL AND NOT (status = 'running' AND claim_token IS NOT NULL)))`

// releaseSets is the SET list shared by the post-run writes. It clears
// the claim and, when a resume was asked for mid-run, puts the row back
// at the head of the queue instead of where the caller was sending it.
// restStatus is the status the row would otherwise take and restNextRun
// the next_run_at expression that goes with it. The row is aliased j.
func releaseSets(restStatus JobStatus, restNextRun string) string {
	return `last_run_at = now(), claimed_at = NULL, claim_token = NULL, recovered_at = NULL,
		status = CASE WHEN j.requeue_pending THEN 'active' ELSE '` + string(restStatus) + `' END,
		next_run_at = CASE WHEN j.requeue_pending THEN now() ELSE ` + restNextRun + ` END,
		requeue_pending = false`
}

// finishJob runs one post-run write and reports what it did. args[0:3]
// are tenant, job and claim token.
func finishJob(ctx context.Context, pool *pgxpool.Pool, what, sets string, args ...any) (JobRelease, error) {
	var requeued bool
	err := pool.QueryRow(ctx, `
		WITH before AS (
			SELECT id, requeue_pending FROM jobs WHERE`+claimFence+` FOR UPDATE
		)
		UPDATE jobs j SET `+sets+`
		FROM before b WHERE j.id = b.id AND j.tenant_id = $1
		RETURNING b.requeue_pending`, args...).Scan(&requeued)
	if errors.Is(err, pgx.ErrNoRows) {
		return JobRelease{}, nil
	}
	if err != nil {
		return JobRelease{}, fmt.Errorf("%s: %w", what, err)
	}
	return JobRelease{Applied: true, Requeued: requeued}, nil
}

// CompleteTask marks a one-time job as completed after execution. claim
// is the token of the claim the run was made under (Job.ClaimToken).
func CompleteTask(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID, lastError *string) (JobRelease, error) {
	return finishJob(ctx, pool, "completing job",
		releaseSets(JobStatusCompleted, "j.next_run_at")+`, last_error = $4`,
		tenantID, jobID, claim, lastError)
}

// UpdateJobAfterRun updates last_run_at, next_run_at, and last_error
// after execution. Flips status back to 'active' so the next cron tick
// can re-claim this recurring job.
func UpdateJobAfterRun(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID, nextRun time.Time, lastError *string) (JobRelease, error) {
	return finishJob(ctx, pool, "updating job after run",
		releaseSets(JobStatusActive, "$5::timestamptz")+`, last_error = $4`,
		tenantID, jobID, claim, lastError, nextRun)
}

// ParkJob takes a job out of the schedule with the reason recorded,
// because it cannot be scheduled again (its cron no longer parses). Left
// 'running' it would be recovered and re-run every few minutes.
func ParkJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID, reason string) (JobRelease, error) {
	_, err := pool.Exec(ctx, `
		UPDATE jobs SET requeue_pending = false WHERE`+claimFence, tenantID, jobID, claim)
	if err != nil {
		return JobRelease{}, fmt.Errorf("parking job: %w", err)
	}
	return finishJob(ctx, pool, "parking job",
		releaseSets(JobStatusInactive, "j.next_run_at")+`, last_error = $4`,
		tenantID, jobID, claim, reason)
}

// UnclaimJob hands a claimed job back untouched (status active, same
// next_run_at) because nothing could run it. Only the claim that holds
// the row may do so.
func UnclaimJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim, resume *uuid.UUID) error {
	_, err := pool.Exec(ctx, `
		UPDATE jobs SET status = $4, claimed_at = NULL, claim_token = NULL,
			resume_session_id = COALESCE(resume_session_id, $6)
		WHERE tenant_id = $1 AND id = $2 AND status = $5
		  AND claim_token IS NOT DISTINCT FROM $3
	`, tenantID, jobID, claim, JobStatusActive, JobStatusRunning, resume)
	if err != nil {
		return fmt.Errorf("returning unclaimed job to active: %w", err)
	}
	return nil
}

// RequeueJobForResumeTx marks the session to resume into and puts the job
// back in the queue, due now. Used by decision-resolution to wake a paused
// workflow. Runs inside the caller's transaction so the event append, job
// flip, and resume marker all land atomically.
//
// A row that is 'running' is not touched beyond the marker: a card can be
// answered while the run that filed it is still going, and flipping the
// row to 'active' under its runner let a second runner claim it and run
// the same job twice at once. The resume is recorded instead
// (requeue_pending) and the finishing runner's own post-run write puts
// the row back in the queue.
func RequeueJobForResumeTx(ctx context.Context, tx pgx.Tx, tenantID, jobID, resumeSessionID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE jobs SET
			resume_session_id = $4,
			requeue_pending = (status = $5),
			next_run_at = CASE WHEN status = $5 THEN next_run_at ELSE now() END,
			claimed_at  = CASE WHEN status = $5 THEN claimed_at ELSE NULL END,
			claim_token = CASE WHEN status = $5 THEN claim_token ELSE NULL END,
			recovered_at = CASE WHEN status = $5 THEN recovered_at ELSE NULL END,
			status = CASE WHEN status = $5 THEN status ELSE $3 END
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, jobID, JobStatusActive, resumeSessionID, JobStatusRunning)
	if err != nil {
		return fmt.Errorf("requeuing job for resume: %w", err)
	}
	return nil
}

// DeferClaimedJob hands back a job the caller holds the claim on, active
// again but not due for an hour, with the reason in last_error. It is for
// a row this binary has no runner for: in a rolling deploy the old binary
// claims rows of a job type only the new one knows, so the row must not
// be retired, and putting it back due now would claim it every tick.
func DeferClaimedJob(ctx context.Context, pool *pgxpool.Pool, tenantID, jobID uuid.UUID, claim *uuid.UUID, reason string) error {
	_, err := pool.Exec(ctx, `
		UPDATE jobs SET status = $4, claimed_at = NULL, claim_token = NULL, last_error = $6,
		       next_run_at = now() + interval '1 hour'
		WHERE tenant_id = $1 AND id = $2 AND status = $5
		  AND claim_token IS NOT DISTINCT FROM $3
	`, tenantID, jobID, claim, JobStatusActive, JobStatusRunning, reason)
	if err != nil {
		return fmt.Errorf("deferring a job with no runner: %w", err)
	}
	return nil
}
