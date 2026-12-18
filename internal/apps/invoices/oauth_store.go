package invoices

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// userTokenRow is a user's connection, decrypted. AccessToken and
// RefreshToken are secrets: never log them or return them to a tool.
type userTokenRow struct {
	CoreBaseURL     string
	ClientID        string
	AccessToken     string
	RefreshToken    string
	AccessExpiresAt time.Time
	Scope           string
	ConnectedAt     time.Time
}

// querier is a pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// loadUserToken reads and decrypts a user's connection; nil when the user
// has none.
func (a *App) loadUserToken(ctx context.Context, q querier, tenantID, userID uuid.UUID, forUpdate bool) (*userTokenRow, error) {
	sql := `SELECT core_base_url, client_id, access_token, refresh_token, access_expires_at, scope, connected_at
		FROM app_invoices_user_tokens WHERE tenant_id = $1 AND user_id = $2`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	var r userTokenRow
	var accessEnc, refreshEnc string
	err := q.QueryRow(ctx, sql, tenantID, userID).Scan(&r.CoreBaseURL, &r.ClientID, &accessEnc, &refreshEnc,
		&r.AccessExpiresAt, &r.Scope, &r.ConnectedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // "not connected" is a normal answer
	}
	if err != nil {
		return nil, fmt.Errorf("loading invoices connection: %w", err)
	}
	if r.AccessToken, err = a.enc.Decrypt(accessEnc); err != nil {
		return nil, fmt.Errorf("decrypting invoices access token: %w", err)
	}
	if refreshEnc != "" {
		if r.RefreshToken, err = a.enc.Decrypt(refreshEnc); err != nil {
			return nil, fmt.Errorf("decrypting invoices refresh token: %w", err)
		}
	}
	return &r, nil
}

// saveUserToken encrypts and stores a user's tokens, replacing any earlier
// connection. refreshed marks a rotation rather than a new connection.
func (a *App) saveUserToken(ctx context.Context, q querier, tenantID, userID uuid.UUID, r userTokenRow, refreshed bool) error {
	accessEnc, err := a.enc.Encrypt(r.AccessToken)
	if err != nil {
		return fmt.Errorf("encrypting invoices access token: %w", err)
	}
	refreshEnc := ""
	if r.RefreshToken != "" {
		if refreshEnc, err = a.enc.Encrypt(r.RefreshToken); err != nil {
			return fmt.Errorf("encrypting invoices refresh token: %w", err)
		}
	}
	var refreshedAt *time.Time
	if refreshed {
		now := a.now()
		refreshedAt = &now
	}
	_, err = q.Exec(ctx, `
		INSERT INTO app_invoices_user_tokens
			(tenant_id, user_id, core_base_url, client_id, access_token, refresh_token, access_expires_at, scope, refreshed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (tenant_id, user_id) DO UPDATE SET
			core_base_url = EXCLUDED.core_base_url, client_id = EXCLUDED.client_id,
			access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token,
			access_expires_at = EXCLUDED.access_expires_at, scope = EXCLUDED.scope, refreshed_at = EXCLUDED.refreshed_at,
			connected_at = CASE WHEN EXCLUDED.refreshed_at IS NULL THEN NOW() ELSE app_invoices_user_tokens.connected_at END
`,
		tenantID, userID, r.CoreBaseURL, r.ClientID, accessEnc, refreshEnc, r.AccessExpiresAt, r.Scope, refreshedAt)
	if err != nil {
		return fmt.Errorf("storing invoices connection: %w", err)
	}
	return nil
}

// deleteUserToken forgets a user's connection.
func (a *App) deleteUserToken(ctx context.Context, q querier, tenantID, userID uuid.UUID) error {
	if _, err := q.Exec(ctx, `DELETE FROM app_invoices_user_tokens WHERE tenant_id = $1 AND user_id = $2`,
		tenantID, userID); err != nil {
		return fmt.Errorf("deleting invoices connection: %w", err)
	}
	return nil
}

// hasUserToken reports whether the user has connected to this core.
func (a *App) hasUserToken(ctx context.Context, tenantID, userID uuid.UUID, coreBaseURL string) (bool, error) {
	var ok bool
	err := a.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM app_invoices_user_tokens
		WHERE tenant_id = $1 AND user_id = $2 AND core_base_url = $3)`, tenantID, userID, coreBaseURL).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking invoices connection: %w", err)
	}
	return ok, nil
}

// oauthFlow is a connect in progress, decrypted.
type oauthFlow struct {
	UserID       uuid.UUID
	BrowserHash  string
	CodeVerifier string
	ClientID     string
	RedirectURI  string
	CoreBaseURL  string
}

// flowTTL bounds a connect: start to callback, login and consent included.
const flowTTL = 15 * time.Minute

func (a *App) insertFlow(ctx context.Context, tenantID uuid.UUID, stateHash string, f oauthFlow) error {
	verifierEnc, err := a.enc.Encrypt(f.CodeVerifier)
	if err != nil {
		return fmt.Errorf("encrypting PKCE verifier: %w", err)
	}
	now := a.now()
	_, err = a.pool.Exec(ctx, `
		INSERT INTO app_invoices_oauth_flows
			(tenant_id, state_hash, user_id, browser_hash, code_verifier, client_id, redirect_uri, core_base_url, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		tenantID, stateHash, f.UserID, f.BrowserHash, verifierEnc, f.ClientID, f.RedirectURI, f.CoreBaseURL, now, now.Add(flowTTL))
	if err != nil {
		return fmt.Errorf("storing invoices connect flow: %w", err)
	}
	// Old flows are useless once expired; tidy this tenant's.
	_, _ = a.pool.Exec(ctx, `DELETE FROM app_invoices_oauth_flows WHERE tenant_id = $1 AND expires_at < $2`,
		tenantID, now.Add(-time.Hour))
	return nil
}

// errFlowGone means the state names no live, unused flow: expired, already
// completed (a replayed callback) or never started.
var errFlowGone = errors.New("connect flow expired or already used")

// claimFlow marks a flow used and returns it. Only one callback can claim
// a flow.
func (a *App) claimFlow(ctx context.Context, tenantID uuid.UUID, stateHash string) (*oauthFlow, error) {
	var f oauthFlow
	var verifierEnc string
	err := a.pool.QueryRow(ctx, `
		UPDATE app_invoices_oauth_flows SET used_at = $3
		WHERE tenant_id = $1 AND state_hash = $2 AND used_at IS NULL AND expires_at > $3
		RETURNING user_id, browser_hash, code_verifier, client_id, redirect_uri, core_base_url`,
		tenantID, stateHash, a.now()).Scan(&f.UserID, &f.BrowserHash, &verifierEnc, &f.ClientID, &f.RedirectURI, &f.CoreBaseURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errFlowGone
	}
	if err != nil {
		return nil, fmt.Errorf("claiming invoices connect flow: %w", err)
	}
	if f.CodeVerifier, err = a.enc.Decrypt(verifierEnc); err != nil {
		return nil, fmt.Errorf("decrypting PKCE verifier: %w", err)
	}
	return &f, nil
}

// registeredClientID returns a client id Kit registered with the core
// through DCR, or "".
func (a *App) registeredClientID(ctx context.Context, tenantID uuid.UUID, coreBaseURL, redirectURI string) (string, error) {
	var id string
	err := a.pool.QueryRow(ctx, `SELECT client_id FROM app_invoices_oauth_clients
		WHERE tenant_id = $1 AND core_base_url = $2 AND redirect_uri = $3`, tenantID, coreBaseURL, redirectURI).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("loading registered client: %w", err)
	}
	return id, nil
}

func (a *App) saveRegisteredClientID(ctx context.Context, tenantID uuid.UUID, coreBaseURL, redirectURI, clientID string) error {
	_, err := a.pool.Exec(ctx, `
		INSERT INTO app_invoices_oauth_clients (tenant_id, core_base_url, redirect_uri, client_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, core_base_url, redirect_uri) DO UPDATE SET client_id = EXCLUDED.client_id`,
		tenantID, coreBaseURL, redirectURI, clientID)
	if err != nil {
		return fmt.Errorf("saving registered client: %w", err)
	}
	return nil
}
