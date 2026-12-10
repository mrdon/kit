package invoices

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/mrdon/kit/internal/apps/integrations"
	"github.com/mrdon/kit/internal/models"
)

// Provider / AuthType identify the tenant's connection to the invoicing core
// in Kit's integrations substrate. One per workspace.
const (
	Provider = "invoices"
	AuthType = "api_key"
)

// ErrNotConfigured means the tenant hasn't connected an invoicing core.
var ErrNotConfigured = errors.New("invoicing core not connected")

// ErrNotReady means the deployment never called Configure (no encryptor).
var ErrNotReady = errors.New("invoices app not configured on this server")

// Config is one tenant's connection, decrypted. APIKey and WebhookSecret
// are secrets: never log them or put them in a tool result.
type Config struct {
	BaseURL          string
	APIKey           string
	WebhookSecret    string
	OwnerSlackUserID string
	NotifyChannel    string
	// AllowAssertedIdentity lets Kit fall back to asserting a person's
	// Slack id (with APIKey) when they haven't connected their own
	// invoicing account. Default true while people connect; turn it off
	// once everyone has. The core's ceiling keeps identity.assert either
	// way: background work (digest, webhook approver lookups) asserts the
	// owner's Slack id.
	AllowAssertedIdentity bool
}

// typeSpec declares the integration form. The API key and the webhook
// signing secret go to the encrypted token columns; the rest is plain
// config.
func typeSpec() integrations.TypeSpec {
	return integrations.TypeSpec{
		Provider:    Provider,
		AuthType:    AuthType,
		DisplayName: "Invoicing core",
		Description: "Connect Kit to your invoicing core so people can draft, issue and look up invoices from Slack. " +
			"Each person then connects their own invoicing account once (Kit acts as them, within what they allow). " +
			"In the core, an owner installs an api_key integration for Kit (its ceiling must include identity.assert, " +
			"for background work and the fallback), issues it an API key, and adds a webhook subscription pointing at Kit's receiver URL " +
			"(https://<kit>/<workspace>/apps/invoices/webhook).",
		Scope: integrations.ScopeTenant,
		Fields: []integrations.FieldSpec{
			{Name: "base_url", Label: "Core URL", InputType: "url", Required: true,
				Help: "The invoicing core's address, e.g. https://invoices.example.com"},
			{Name: "api_key", Label: "Integration API key", InputType: "password", Target: integrations.TargetPrimaryToken,
				Required: true, Help: "Starts with inv_key_. Shown once by the core when it was issued."},
			{Name: "webhook_secret", Label: "Webhook signing secret", InputType: "password",
				Target: integrations.TargetSecondaryToken, Required: false,
				Help: "Starts with inv_whsec_. Without it Kit rejects every webhook."},
			{Name: "owner_slack_user_id", Label: "Owner's Slack user id", InputType: "text", Required: false,
				Help: "The owner Kit acts for in the background: the daily attention digest and looking up approvers for webhooks. e.g. U0123ABCD"},
			{Name: "notify_channel", Label: "Notification channel id (optional)", InputType: "text", Required: false,
				Help: "A Slack channel id where Kit posts invoice and payment events. Leave blank for none."},
			{Name: "allow_asserted_identity", Label: "Act for people who haven't connected (yes/no)", InputType: "text",
				Required: false, Default: "yes",
				Help: "yes: someone who hasn't connected their own invoicing account is still served, with Kit asserting " +
					"their Slack id (needs identity.assert in the core). no: they're asked to connect first."},
		},
	}
}

// LoadConfig reads and decrypts the tenant's connection. Every lookup is by
// tenant: one tenant's key can never be used for another's calls.
func (a *App) LoadConfig(ctx context.Context, tenantID uuid.UUID) (*Config, error) {
	if a.enc == nil || a.pool == nil {
		return nil, ErrNotReady
	}
	integ, err := models.GetIntegration(ctx, a.pool, tenantID, Provider, AuthType, nil)
	if err != nil {
		return nil, fmt.Errorf("loading invoices integration: %w", err)
	}
	if integ == nil {
		return nil, ErrNotConfigured
	}
	primaryEnc, secondaryEnc, err := models.GetIntegrationTokens(ctx, a.pool, tenantID, integ.ID)
	if err != nil {
		return nil, fmt.Errorf("loading invoices tokens: %w", err)
	}
	if primaryEnc == "" {
		return nil, ErrNotConfigured
	}
	cfg := &Config{
		BaseURL:               configString(integ.Config, "base_url"),
		OwnerSlackUserID:      configString(integ.Config, "owner_slack_user_id"),
		NotifyChannel:         configString(integ.Config, "notify_channel"),
		AllowAssertedIdentity: allowAsserted(configString(integ.Config, "allow_asserted_identity")),
	}
	if cfg.APIKey, err = a.enc.Decrypt(primaryEnc); err != nil {
		return nil, fmt.Errorf("decrypting invoices API key: %w", err)
	}
	if secondaryEnc != "" {
		if cfg.WebhookSecret, err = a.enc.Decrypt(secondaryEnc); err != nil {
			return nil, fmt.Errorf("decrypting invoices webhook secret: %w", err)
		}
	}
	if err := validBaseURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	return cfg, nil
}

// clientFor builds a client for the tenant's core.
func (a *App) clientFor(ctx context.Context, tenantID uuid.UUID) (*Client, *Config, error) {
	cfg, err := a.LoadConfig(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	return NewClient(cfg.BaseURL, cfg.APIKey, a.httpClient), cfg, nil
}

// validBaseURL refuses anything but an absolute http(s) URL, so a typo
// can't send the API key somewhere odd.
func validBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("the invoicing core URL %q is not an absolute http(s) URL; reconnect the integration", raw)
	}
	return nil
}

// allowAsserted reads the fallback switch: on unless explicitly turned off.
func allowAsserted(v string) bool {
	switch strings.ToLower(v) {
	case "no", "false", "off", "0":
		return false
	default:
		return true
	}
}

func configString(cfg map[string]any, key string) string {
	v, _ := cfg[key].(string)
	return strings.TrimSpace(v)
}
