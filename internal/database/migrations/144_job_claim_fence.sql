-- +goose Up

-- claim_token identifies one claim on a jobs row. It is minted when the
-- row flips to 'running' and every later write by that claim (heartbeat,
-- completion) names it, so a scheduler whose claim was recovered and
-- re-claimed by another cannot overwrite the row the new claim owns.
ALTER TABLE jobs ADD COLUMN claim_token UUID;

-- recovered_at is stamped when the stuck-row sweep hands a 'running' row
-- back, and cleared when a run of the row completes. A claim that finds
-- it set knows the claim before it was abandoned, not finished.
ALTER TABLE jobs ADD COLUMN recovered_at TIMESTAMPTZ;

-- requeue_pending records that a resume was asked for while the row was
-- running (a decision card answered mid-run). The finishing runner then
-- puts the row straight back in the queue instead of the row being
-- re-queued, and run a second time, under the runner that still has it.
ALTER TABLE jobs ADD COLUMN requeue_pending BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE jobs DROP COLUMN IF EXISTS requeue_pending;
ALTER TABLE jobs DROP COLUMN IF EXISTS recovered_at;
ALTER TABLE jobs DROP COLUMN IF EXISTS claim_token;
