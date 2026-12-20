package googlecalendar

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Scopes other Google features ask the tenant's service account for. The
// credential is one key; the scope is chosen per use, so a read-only feature
// never holds a token that can write.
const (
	ScopeDriveReadonly = "https://www.googleapis.com/auth/drive.readonly"
	ScopeDrive         = "https://www.googleapis.com/auth/drive"
)

// Credential is the tenant's service account, narrowed to one scope. It is
// what a feature outside this package (Google Drive) holds to call Google as
// the tenant: never the key itself.
type Credential struct {
	// Config is the integration row's config (calendar_id,
	// drive_root_folder_id, ...).
	Config map[string]any
	// Email is the service account's address: what a folder or file is
	// shared with to be visible to Kit.
	Email string

	mint   func(ctx context.Context) (string, time.Time, error)
	mu     sync.Mutex
	token  string
	expiry time.Time
}

// Token returns a live access token for the credential's scope, minting
// one when none is cached.
func (c *Credential) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expiry) > time.Minute {
		return c.token, nil
	}
	tok, exp, err := c.mint(ctx)
	if err != nil {
		return "", err
	}
	c.token, c.expiry = tok, exp
	return tok, nil
}

// Invalidate drops the cached token, so the next Token call mints a new
// one (after a 401).
func (c *Credential) Invalidate() {
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
}

// LoadCredential returns the tenant's service account as a credential for
// one scope. It is the tenant's own key only: another workspace's integration
// is never consulted. ErrNotConfigured means the tenant has not connected
// Google.
func (a *App) LoadCredential(ctx context.Context, tenantID uuid.UUID, scope string) (*Credential, error) {
	key, integ, err := a.loadKey(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return &Credential{
		Config: integ.Config,
		Email:  key.ClientEmail,
		mint: func(ctx context.Context) (string, time.Time, error) {
			return mintAccessToken(ctx, key, scope)
		},
	}, nil
}
