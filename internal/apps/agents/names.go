package agents

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// slackChannelID matches a Slack channel ID: a public (C) or private (G)
// channel. Not a DM: an agent's home is somewhere a team can see.
var slackChannelID = regexp.MustCompile(`^[CG][A-Z0-9]{2,}$`)

// reservedNames can't be an agent's name. An agent posts in Slack under
// its name, with the bot's "APP" badge the only sign it isn't who it says;
// these are the names that would read as the bot itself. Kit doesn't
// record what a workspace called its bot, so the product's name stands in.
var reservedNames = []string{"kit", "slackbot"}

// checkName refuses a name an agent must not post under: the bot's own, or
// a person's. Matching ignores case and surrounding space.
func (s *AgentService) checkName(ctx context.Context, tenantID uuid.UUID, name string) error {
	name = strings.TrimSpace(name)
	for _, r := range reservedNames {
		if strings.EqualFold(name, r) {
			return fmt.Errorf("an agent can't be called %q: that name reads as the bot itself", name)
		}
	}
	var taken bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM users
			WHERE tenant_id = $1 AND NOT is_agent AND lower(btrim(display_name)) = lower($2))`,
		tenantID, name).Scan(&taken)
	if err != nil {
		return fmt.Errorf("checking agent name: %w", err)
	}
	if taken {
		return errors.New("an agent can't have the same name as a person in this workspace: its Slack posts would read as theirs")
	}
	return nil
}
