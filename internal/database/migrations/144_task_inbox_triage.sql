-- +goose Up

-- Inbox triage (the agent path that can replace the legacy email intake
-- for a workspace) keeps its place in each mailbox by UID, not by date:
-- "everything after UID n, oldest first" cannot drop mail however much
-- arrived between two reads, where "the newest 40 since a date" can.
--
-- last_uid is the last message a finished run was shown. A run in flight
-- records what it was shown in pending_*; only its proper finish moves
-- last_uid, so a failed run's batch is read again.
--
-- A mailbox is read once per trigger binding (docs/agent-tasks-and-subagents.md,
-- email.new_mail), so two bindings on one mailbox each see all of its mail and
-- each keeps its own place. binding_id is the trigger binding, or the nil UUID
-- for the older schedule path, which has no binding. No foreign key: the nil
-- UUID names nothing, and trigger_bindings is created after this table.
CREATE TABLE app_task_triage_mailboxes (
    tenant_id      UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    binding_id     UUID NOT NULL,
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    -- false until the first read has set the place: a row also holds the
    -- backoff of a mailbox that would not open.
    placed         BOOLEAN NOT NULL DEFAULT true,
    uid_validity   BIGINT NOT NULL,
    last_uid       BIGINT NOT NULL,
    -- app_task_email_intake.last_scanned_at as triage last read or wrote
    -- it. If the legacy scan has moved that on since (triage was off for
    -- a while), triage takes its place from there instead of replaying.
    legacy_mark    TIMESTAMPTZ,
    pending_uid    BIGINT,
    pending_date   TIMESTAMPTZ,
    -- The batch in flight: a UUID the poll mints (a run's id on the older
    -- schedule path). Only its settling moves last_uid.
    pending_batch_id UUID,
    -- The batch was shown to a run (its payload was built). A batch that was
    -- never shown has nothing to count against its mail when its run ends.
    pending_shown  BOOLEAN NOT NULL DEFAULT false,
    -- Consecutive runs that did not finish on the same batch.
    failures       INTEGER NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A batch a run cannot finish is halved and tried again instead of
    -- being passed over, so the mailbox remembers how many messages its
    -- next batch may hold and how many the run in flight was shown. The
    -- run in flight also counts the tasks and briefings it has made: both
    -- are capped at the size of its batch.
    batch_size        INTEGER,
    pending_count     INTEGER,
    pending_tasks     INTEGER NOT NULL DEFAULT 0,
    pending_briefings INTEGER NOT NULL DEFAULT 0,
    -- How many runs in a row on one batch ended for a reason that says
    -- nothing about its mail (the API was down), so a batch that keeps
    -- meeting one is eventually counted as failing.
    infra_runs        INT NOT NULL DEFAULT 0,
    -- Reads in a row that could not open the mailbox, and when the last one
    -- did not: a mailbox that keeps failing is left alone for a while.
    fetch_failures    INT NOT NULL DEFAULT 0,
    fetch_failed_at   TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, binding_id, user_id)
);

-- Every message a triage run was shown. It is the claim that makes a
-- message handled once per mailbox (the unique index on message_id: a
-- second copy of one email in the same mailbox is not triaged again; the
-- same email sent to three people is triaged for each of them), and the
-- link from a task back to the mail it came from, which is what lets
-- "ignore mail like this" be offered when such a task is cancelled.
-- Nobody can suppress another mailbox's mail by sending a guessed
-- Message-ID to their own.
CREATE TABLE app_task_triage_mail (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    binding_id    UUID NOT NULL,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    uid_validity  BIGINT NOT NULL,
    uid           BIGINT NOT NULL,
    message_id    TEXT NOT NULL DEFAULT '',
    from_addr     TEXT NOT NULL DEFAULT '',
    subject       TEXT NOT NULL DEFAULT '',
    agent_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    -- The batch that was shown the message (see pending_batch_id).
    batch_id      UUID NOT NULL,
    task_id       UUID REFERENCES app_tasks(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The Date header of the message, kept beside its From so that a
    -- repeated Message-ID counts as a duplicate only when sender and date
    -- agree too.
    mail_date     TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, binding_id, user_id, uid_validity, uid)
);
CREATE UNIQUE INDEX app_task_triage_mail_mailbox_message
    ON app_task_triage_mail (tenant_id, binding_id, user_id, message_id) WHERE message_id <> '';
CREATE INDEX app_task_triage_mail_task
    ON app_task_triage_mail (tenant_id, task_id) WHERE task_id IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS app_task_triage_mail;
DROP TABLE IF EXISTS app_task_triage_mailboxes;
