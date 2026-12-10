package invoices

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// CardSurface is the slice of Kit's card service this app uses. Injected
// (cmd/kit adapts the concrete CardService) so this package never imports
// internal/apps/cards, the same way the vault and menu apps do it.
type CardSurface interface {
	// CreateApprovalCard posts a decision card pointing the approver at the
	// core's approval page. Its only option dismisses the card: Kit never
	// decides an approval itself.
	CreateApprovalCard(ctx context.Context, tenantID uuid.UUID, in CardInput) (uuid.UUID, error)
	// CreateBriefing posts an informational card.
	CreateBriefing(ctx context.Context, tenantID uuid.UUID, in CardInput) (uuid.UUID, error)
	// CloseCard takes a card out of the stack, appending note to its body.
	CloseCard(ctx context.Context, tenantID, cardID uuid.UUID, note string) error
}

// CardInput is a card to create. Empty UserIDs and Roles means
// tenant-wide; set at least one of them.
type CardInput struct {
	Title     string
	Body      string
	UserIDs   []uuid.UUID
	Roles     []string
	Severity  string // briefings: info, notable or important
	ExpiresAt *time.Time
}

// Notifier sends Slack messages through Kit's existing paths: DMs through
// the messenger, channel and thread posts with the tenant's bot.
type Notifier interface {
	DM(ctx context.Context, tenantID uuid.UUID, slackUserID, text string) error
	Post(ctx context.Context, tenantID uuid.UUID, channel, threadTS, text string) error
}
