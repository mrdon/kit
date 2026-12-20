-- +goose Up

-- Retention is measured from when a version stopped being the current
-- one, not from when it was written: a file last changed a year ago and
-- overwritten today must keep its year-old version for the full window.
ALTER TABLE file_versions ADD COLUMN superseded_at TIMESTAMPTZ;

-- Versions written before this column existed: each was replaced when the
-- next one of its file was saved.
UPDATE file_versions v
SET superseded_at = (
    SELECT min(n.created_at) FROM file_versions n
    WHERE n.tenant_id = v.tenant_id AND n.file_id = v.file_id AND n.created_at > v.created_at)
WHERE v.superseded_at IS NULL;

CREATE INDEX file_versions_superseded ON file_versions (tenant_id, superseded_at)
    WHERE superseded_at IS NOT NULL;

-- A note is read by every agent that can see the file, and it is not
-- versioned: record who wrote the one that is there.
ALTER TABLE files
    ADD COLUMN note_by UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN note_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE files DROP COLUMN IF EXISTS note_at, DROP COLUMN IF EXISTS note_by;
DROP INDEX IF EXISTS file_versions_superseded;
ALTER TABLE file_versions DROP COLUMN IF EXISTS superseded_at;
