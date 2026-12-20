-- +goose Up
-- A decision card the tool registry built for a gated call (as opposed to one
-- any caller wrote with create_decision). Tools that prepare their own card
-- (send_email, grant_delegation) accept an approval only from such a card.
ALTER TABLE app_card_decisions ADD COLUMN built_by_gate BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE app_card_decisions DROP COLUMN built_by_gate;
