-- +goose Up

-- One jobs row per binding of the "schedule" trigger kind (job_type
-- 'trigger_schedule'; config->>'binding_id' names the binding).
CREATE UNIQUE INDEX jobs_trigger_schedule_binding
    ON jobs (tenant_id, (config->>'binding_id'))
    WHERE job_type = 'trigger_schedule';

-- A workspace that named a promo copywriter keeps drafting: its setting
-- becomes a binding of events.promo_due, which is now what decides who
-- drafts promo copy. app_event_promo_copywriter stays, unused.
INSERT INTO trigger_bindings (tenant_id, id, kind, agent_user_id, role_id, settings, enabled, created_by)
SELECT c.tenant_id, gen_random_uuid(), 'events.promo_due', c.agent_user_id, c.role_id, '{}', true, c.set_by
FROM app_event_promo_copywriter c
WHERE c.role_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM trigger_bindings b
                  WHERE b.tenant_id = c.tenant_id AND b.kind = 'events.promo_due');

-- +goose Down
DROP INDEX IF EXISTS jobs_trigger_schedule_binding;
