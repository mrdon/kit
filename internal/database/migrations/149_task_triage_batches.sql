-- +goose Up

-- Inbox triage, after review. A batch a run cannot finish is halved and
-- tried again instead of being passed over, so the mailbox remembers how
-- many messages its next batch may hold and how many the run in flight
-- was shown. The run in flight also counts the tasks and briefings it
-- has made: both are capped at the size of its batch.
ALTER TABLE app_task_triage_mailboxes
    ADD COLUMN IF NOT EXISTS batch_size        INTEGER,
    ADD COLUMN IF NOT EXISTS pending_count     INTEGER,
    ADD COLUMN IF NOT EXISTS pending_tasks     INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS pending_briefings INTEGER NOT NULL DEFAULT 0;

-- A message is handled once per mailbox, not once per workspace: mail to
-- two people is each one's to triage, and nobody can suppress another
-- mailbox's mail by sending a guessed Message-ID to their own.
-- 147 was edited to create this index in place of the tenant-wide
-- app_task_triage_mail_message; this line is for a database that ran the
-- earlier 147.
CREATE UNIQUE INDEX IF NOT EXISTS app_task_triage_mail_mailbox_message
    ON app_task_triage_mail (tenant_id, user_id, message_id) WHERE message_id <> '';

-- +goose Down
DROP INDEX IF EXISTS app_task_triage_mail_mailbox_message;
ALTER TABLE app_task_triage_mailboxes
    DROP COLUMN IF EXISTS batch_size, DROP COLUMN IF EXISTS pending_count,
    DROP COLUMN IF EXISTS pending_tasks, DROP COLUMN IF EXISTS pending_briefings;
