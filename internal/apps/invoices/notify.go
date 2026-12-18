package invoices

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services/messenger"
	kitslack "github.com/mrdon/kit/internal/slack"
)

// slackNotifier is the production Notifier.
type slackNotifier struct {
	pool      *pgxpool.Pool
	enc       *crypto.Encryptor
	messenger messenger.Messenger
}

// DM sends a direct message through the messenger, so it lands in the
// same session machinery as every other Kit DM.
func (n *slackNotifier) DM(ctx context.Context, tenantID uuid.UUID, slackUserID, text string) error {
	if n.messenger == nil {
		return errors.New("messenger not configured")
	}
	_, err := n.messenger.Send(ctx, messenger.SendRequest{
		TenantID:  tenantID,
		Channel:   "slack",
		Recipient: messenger.Recipient{SlackUserID: slackUserID},
		Body:      text,
		Origin:    AppName,
	})
	if err != nil {
		return fmt.Errorf("sending invoices DM: %w", err)
	}
	return nil
}

// Post writes to a channel (or a thread in it) as the tenant's bot.
func (n *slackNotifier) Post(ctx context.Context, tenantID uuid.UUID, channel, threadTS, text string) error {
	if n.enc == nil || n.pool == nil {
		return errors.New("slack posting not configured")
	}
	tenant, err := models.GetTenantByID(ctx, n.pool, tenantID)
	if err != nil {
		return fmt.Errorf("loading tenant: %w", err)
	}
	if tenant == nil {
		return fmt.Errorf("tenant %s not found", tenantID)
	}
	token, err := n.enc.Decrypt(tenant.BotToken)
	if err != nil {
		return fmt.Errorf("decrypting bot token: %w", err)
	}
	if err := kitslack.NewClient(token).PostMessage(ctx, channel, threadTS, text); err != nil {
		return fmt.Errorf("posting invoices notice: %w", err)
	}
	return nil
}
