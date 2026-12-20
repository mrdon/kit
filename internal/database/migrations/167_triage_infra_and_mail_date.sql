-- +goose Up

-- Triage: how many runs in a row on one batch ended for a reason that
-- says nothing about its mail (the API was down), so a batch that keeps
-- meeting one is eventually counted as failing. And the Date header of
-- each message seen, kept beside its From so that a repeated Message-ID
-- counts as a duplicate only when sender and date agree too. Additive.
ALTER TABLE app_task_triage_mailboxes
    ADD COLUMN infra_runs INT NOT NULL DEFAULT 0;

ALTER TABLE app_task_triage_mail
    ADD COLUMN mail_date TIMESTAMPTZ;

-- +goose Down
ALTER TABLE app_task_triage_mail DROP COLUMN mail_date;
ALTER TABLE app_task_triage_mailboxes DROP COLUMN infra_runs;
