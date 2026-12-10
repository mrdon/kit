package invoices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrNotConnected means the user has no connection to this core.
var ErrNotConnected = errors.New("not connected to the invoicing core")

// ErrReconnect means the user's connection died (revoked, expired at the
// session limit, or killed by the core's refresh-token reuse detection).
// Kit has forgotten it; the user must connect again.
var ErrReconnect = errors.New("the invoicing connection ended; connect again")

// refreshMargin refreshes an access token this long before it expires, so
// a call doesn't start with a token that dies in flight.
const refreshMargin = time.Minute

// tokenSource hands out a user's current access token for one core.
type tokenSource interface {
	// AccessToken returns a live access token. rejected is a token the core
	// just refused (401); it is never returned again.
	AccessToken(ctx context.Context, rejected string) (string, error)
}

// userTokens is the token source for one Kit user.
type userTokens struct {
	app         *App
	tenantID    uuid.UUID
	userID      uuid.UUID
	coreBaseURL string
}

func (a *App) tokensFor(tenantID, userID uuid.UUID, coreBaseURL string) *userTokens {
	return &userTokens{app: a, tenantID: tenantID, userID: userID, coreBaseURL: coreBase(coreBaseURL)}
}

// AccessToken implements tokenSource.
func (u *userTokens) AccessToken(ctx context.Context, rejected string) (string, error) {
	row, err := u.app.loadUserToken(ctx, u.app.pool, u.tenantID, u.userID, false)
	if err != nil {
		return "", err
	}
	if row == nil || coreBase(row.CoreBaseURL) != u.coreBaseURL {
		return "", ErrNotConnected
	}
	if u.usable(row, rejected) {
		return row.AccessToken, nil
	}
	return u.refresh(ctx, rejected)
}

func (u *userTokens) usable(row *userTokenRow, rejected string) bool {
	return row.AccessToken != rejected && u.app.now().Add(refreshMargin).Before(row.AccessExpiresAt)
}

// refreshLocks serialises refreshes per user inside this process, so a
// burst of concurrent tool calls makes one refresh, not one each (the core
// would treat the second use of a rotated refresh token as theft). The row
// lock below does the same across processes.
var refreshLocks sync.Map // key string -> *sync.Mutex

func (u *userTokens) lock() func() {
	m, _ := refreshLocks.LoadOrStore(u.tenantID.String()+"/"+u.userID.String(), &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// refresh rotates the user's tokens under a row lock. Whoever gets the
// lock second finds the new token and uses it. A dead grant (invalid_grant)
// deletes the connection and returns ErrReconnect.
func (u *userTokens) refresh(ctx context.Context, rejected string) (string, error) {
	defer u.lock()()
	var access string
	dead := false
	err := pgx.BeginFunc(ctx, u.app.pool, func(tx pgx.Tx) error {
		row, err := u.app.loadUserToken(ctx, tx, u.tenantID, u.userID, true)
		if err != nil {
			return err
		}
		if row == nil || coreBase(row.CoreBaseURL) != u.coreBaseURL {
			return ErrNotConnected
		}
		if u.usable(row, rejected) {
			access = row.AccessToken
			return nil
		}
		if row.RefreshToken == "" {
			dead = true
			return u.app.deleteUserToken(ctx, tx, u.tenantID, u.userID)
		}
		ans, err := u.app.refreshGrant(ctx, row)
		if grantDead(err) {
			dead = true
			return u.app.deleteUserToken(ctx, tx, u.tenantID, u.userID)
		}
		if err != nil {
			return err
		}
		next := *row
		next.AccessToken, next.AccessExpiresAt = ans.AccessToken, u.app.expiresAt(ans)
		if ans.RefreshToken != "" {
			next.RefreshToken = ans.RefreshToken
		}
		access = next.AccessToken
		return u.app.saveUserToken(ctx, tx, u.tenantID, u.userID, next, true)
	})
	if err != nil {
		return "", fmt.Errorf("refreshing invoices token: %w", err)
	}
	if dead {
		slog.Info("invoices: connection ended at the core; user must reconnect",
			"tenant_id", u.tenantID, "user_id", u.userID)
		return "", ErrReconnect
	}
	return access, nil
}

// disconnect revokes the user's session at the core and forgets it. The
// connection is forgotten even if the core can't be reached; the returned
// error says the revocation didn't happen.
func (a *App) disconnect(ctx context.Context, tenantID, userID uuid.UUID) (bool, error) {
	u := a.tokensFor(tenantID, userID, "")
	defer u.lock()()
	row, err := a.loadUserToken(ctx, a.pool, tenantID, userID, false)
	if err != nil {
		return false, err
	}
	if row == nil {
		return false, nil
	}
	revokeErr := a.revokeAtCore(ctx, row.CoreBaseURL, row.ClientID, firstNonEmpty(row.RefreshToken, row.AccessToken))
	if err := a.deleteUserToken(ctx, a.pool, tenantID, userID); err != nil {
		return true, err
	}
	if revokeErr != nil {
		slog.Warn("invoices: revoking at the core failed", "tenant_id", tenantID, "user_id", userID, "error", revokeErr)
		return true, revokeErr
	}
	return true, nil
}
