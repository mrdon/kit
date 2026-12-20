-- +goose Up
-- Who last changed a binding. The tasks it opens are asked for by the person
-- whose settings they run on, so a non-admin editing an admin's binding takes
-- over. No foreign key: a deleted editor must still count as "not an admin".
ALTER TABLE trigger_bindings ADD COLUMN last_edited_by UUID;

-- +goose Down
ALTER TABLE trigger_bindings DROP COLUMN last_edited_by;
