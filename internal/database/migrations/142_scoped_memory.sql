-- +goose Up

-- Scoped memory for named agents (docs/agent-swarm.md section 6).
--
-- Tenant, role and personal memories keep using their scopes row and leave
-- every column below NULL. An agent's memory hangs off the agent's own
-- user scope row (so a query that only knows about scopes still shows it
-- to nobody but that agent) and names the agent in agent_user_id. With
-- subject_user_id set it is "agent + user": that agent's memory about one
-- person, read only in runs whose subject is that person, and by that
-- person.
ALTER TABLE memories
  ADD COLUMN agent_user_id   UUID REFERENCES users(id) ON DELETE CASCADE,
  ADD COLUMN subject_user_id UUID REFERENCES users(id) ON DELETE CASCADE,
  ADD COLUMN kind            TEXT,
  ADD COLUMN name            TEXT,
  ADD COLUMN description     TEXT,
  ADD COLUMN expires_at      TIMESTAMPTZ,
  ADD COLUMN last_read_at    TIMESTAMPTZ,
  -- Who last wrote the memory (saved, overwrote or edited it). NULL for
  -- rows from before this migration. It decides what a non-admin or an
  -- agent may change in a shared scope, and keeps anything an agent wrote
  -- to a role out of people's standing instructions.
  ADD COLUMN author_user_id  UUID REFERENCES users(id) ON DELETE SET NULL;

-- NULL kind is a memory saved before kinds existed; it reads as a fact.
ALTER TABLE memories
  ADD CONSTRAINT memories_kind_check
    CHECK (kind IS NULL OR kind IN ('fact', 'feedback', 'reference')),
  ADD CONSTRAINT memories_subject_needs_agent_check
    CHECK (subject_user_id IS NULL OR agent_user_id IS NOT NULL);

-- What agents saved under scope 'user' before this migration was already
-- theirs alone; say so in the new column.
UPDATE memories m
   SET agent_user_id = sc.user_id
  FROM scopes sc
  JOIN users u ON u.id = sc.user_id AND u.tenant_id = sc.tenant_id
 WHERE sc.id = m.scope_id
   AND sc.tenant_id = m.tenant_id
   AND u.is_agent
   AND m.agent_user_id IS NULL;

-- A name is unique within its exact scope, whatever its case: saving it
-- again overwrites. Agent + user memories share the agent's scope row, so
-- the subject is part of the key.
CREATE UNIQUE INDEX memories_scope_subject_name_idx
  ON memories (scope_id, COALESCE(subject_user_id, '00000000-0000-0000-0000-000000000000'::uuid), lower(name))
  WHERE name IS NOT NULL;

CREATE INDEX memories_agent_idx
  ON memories (tenant_id, agent_user_id) WHERE agent_user_id IS NOT NULL;
CREATE INDEX memories_subject_idx
  ON memories (tenant_id, subject_user_id) WHERE subject_user_id IS NOT NULL;

-- +goose Down

DROP INDEX IF EXISTS memories_subject_idx;
DROP INDEX IF EXISTS memories_agent_idx;
DROP INDEX IF EXISTS memories_scope_subject_name_idx;
ALTER TABLE memories
  DROP CONSTRAINT IF EXISTS memories_subject_needs_agent_check,
  DROP CONSTRAINT IF EXISTS memories_kind_check;
ALTER TABLE memories
  DROP COLUMN author_user_id,
  DROP COLUMN last_read_at,
  DROP COLUMN expires_at,
  DROP COLUMN description,
  DROP COLUMN name,
  DROP COLUMN kind,
  DROP COLUMN subject_user_id,
  DROP COLUMN agent_user_id;
