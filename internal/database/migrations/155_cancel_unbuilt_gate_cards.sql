-- +goose Up
-- Cards made before built_by_gate existed (154) can no longer approve the
-- tools that only accept a card the gate built. Cancel the pending ones so
-- nobody is left tapping a card that does nothing; asking again files a fresh
-- one. Idempotent: it touches only pending cards without the flag.
UPDATE app_cards c
SET state = 'cancelled', terminal_at = now(), updated_at = now()
FROM app_card_decisions d
WHERE d.tenant_id = c.tenant_id AND d.card_id = c.id
  AND c.state = 'pending' AND NOT d.built_by_gate
  AND EXISTS (
    SELECT 1 FROM app_card_decision_options o
    WHERE o.tenant_id = c.tenant_id AND o.card_id = c.id
      AND o.tool_name IN ('send_email', 'grant_delegation', 'purge_kept_file', 'clear_anthropic_key'));

-- +goose Down
SELECT 1;
