package scripts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/tools/approval"
)

// Errors the store returns.
var (
	ErrNotFound = errors.New("script not found")
	// ErrNameTaken is returned when the scope already has a script of
	// that name.
	ErrNameTaken = errors.New("a script with that name already exists in that scope")
	// ErrTooManyScripts is returned at the per-tenant cap.
	ErrTooManyScripts = errors.New("this workspace has as many scripts as it may hold")
	// ErrStale is returned when the version being bound or approved is no
	// longer the script's draft: a newer one was saved, or it was already
	// approved.
	ErrStale = errors.New("that version is no longer the script's draft")
)

// Store reads and writes the script tables. Every query is scoped to a
// tenant.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns the store on Postgres.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const scriptColumns = `id, tenant_id, name, scope_kind, scope_id, status, approved_version_id,
	approved_sha256, draft_version_id, created_by, retired_at, created_at, updated_at`

func scanScript(row pgx.Row) (*Script, error) {
	var s Script
	err := row.Scan(&s.ID, &s.TenantID, &s.Name, &s.Scope.Kind, &s.Scope.ID, &s.Status, &s.ApprovedVersionID,
		&s.ApprovedSHA256, &s.DraftVersionID, &s.CreatedBy, &s.RetiredAt, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading script: %w", err)
	}
	return &s, nil
}

const versionColumns = `id, tenant_id, script_id, version, source, spec, sha256, created_by, created_at,
	card_id, review_sha256, requested_by, requested_via, approved_by, approved_at, resolve_token`

func scanVersion(row pgx.Row) (*Version, error) {
	var v Version
	var spec string
	err := row.Scan(&v.ID, &v.TenantID, &v.ScriptID, &v.Number, &v.Source, &spec, &v.SHA256, &v.CreatedBy, &v.CreatedAt,
		&v.CardID, &v.ReviewSHA256, &v.RequestedBy, &v.RequestedVia, &v.ApprovedBy, &v.ApprovedAt, &v.ResolveToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading script version: %w", err)
	}
	if err := json.Unmarshal([]byte(spec), &v.Spec); err != nil {
		return nil, fmt.Errorf("reading script version %s: %w", v.ID, err)
	}
	return &v, nil
}

// Draft is a new version to store.
type Draft struct {
	TenantID uuid.UUID
	By       uuid.UUID
	Source   string
	Spec     Spec
}

func insertVersion(ctx context.Context, tx pgx.Tx, d Draft, scriptID uuid.UUID, number int) (*Version, error) {
	spec, err := json.Marshal(d.Spec)
	if err != nil {
		return nil, fmt.Errorf("encoding spec: %w", err)
	}
	sum, err := ContentHash(d.Source, d.Spec)
	if err != nil {
		return nil, err
	}
	v, err := scanVersion(tx.QueryRow(ctx, `
		INSERT INTO script_versions (tenant_id, script_id, version, source, spec, sha256, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING `+versionColumns, d.TenantID, scriptID, number, d.Source, string(spec), sum, d.By))
	if err != nil {
		return nil, err
	}
	// Older drafts nobody approved are replaced, not kept: only the
	// newest draft can be approved, and approved versions are history.
	if _, err := tx.Exec(ctx, `
		DELETE FROM script_versions
		WHERE tenant_id = $1 AND script_id = $2 AND approved_at IS NULL AND id <> $3`,
		d.TenantID, scriptID, v.ID); err != nil {
		return nil, fmt.Errorf("replacing the old draft: %w", err)
	}
	return v, nil
}

// Create stores a new script with its first draft version.
func (s *Store) Create(ctx context.Context, name string, scope Scope, d Draft) (*Script, *Version, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM scripts WHERE tenant_id = $1`, d.TenantID).Scan(&n); err != nil {
		return nil, nil, fmt.Errorf("counting scripts: %w", err)
	}
	if n >= MaxScriptsPerTenant {
		return nil, nil, ErrTooManyScripts
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO scripts (tenant_id, name, scope_kind, scope_id, created_by)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, d.TenantID, name, scope.Kind, scope.ID, d.By).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil, nil, ErrNameTaken
	}
	if err != nil {
		return nil, nil, fmt.Errorf("creating script: %w", err)
	}
	return s.finishDraft(ctx, tx, d, id, 1)
}

// AddDraft stores a new draft version of an existing script. The
// approved version, if there is one, is untouched and keeps running.
func (s *Store) AddDraft(ctx context.Context, scriptID uuid.UUID, d Draft) (*Script, *Version, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var next int
	// The row lock serializes two saves of one script.
	if err := tx.QueryRow(ctx, `SELECT 1 FROM scripts WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
		d.TenantID, scriptID).Scan(&next); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("locking script: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(max(version), 0) + 1 FROM script_versions WHERE tenant_id = $1 AND script_id = $2`,
		d.TenantID, scriptID).Scan(&next); err != nil {
		return nil, nil, fmt.Errorf("numbering version: %w", err)
	}
	return s.finishDraft(ctx, tx, d, scriptID, next)
}

func (s *Store) finishDraft(ctx context.Context, tx pgx.Tx, d Draft, scriptID uuid.UUID, number int) (*Script, *Version, error) {
	v, err := insertVersion(ctx, tx, d, scriptID, number)
	if err != nil {
		return nil, nil, err
	}
	sc, err := scanScript(tx.QueryRow(ctx, `
		UPDATE scripts SET draft_version_id = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 RETURNING `+scriptColumns, d.TenantID, scriptID, v.ID))
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("saving draft: %w", err)
	}
	return sc, v, nil
}

// Get returns a script by id.
func (s *Store) Get(ctx context.Context, tenantID, id uuid.UUID) (*Script, error) {
	return scanScript(s.pool.QueryRow(ctx,
		`SELECT `+scriptColumns+` FROM scripts WHERE tenant_id = $1 AND id = $2`, tenantID, id))
}

// Find returns the script of that name in one scope.
func (s *Store) Find(ctx context.Context, tenantID uuid.UUID, scope Scope, name string) (*Script, error) {
	return scanScript(s.pool.QueryRow(ctx, `
		SELECT `+scriptColumns+` FROM scripts
		WHERE tenant_id = $1 AND scope_kind = $2 AND scope_id = $3 AND name = $4`,
		tenantID, scope.Kind, scope.ID, name))
}

// Filter picks the scopes a listing covers. The tenant scope is always
// included; a scope not named here is not returned.
type Filter struct {
	RoleIDs   []uuid.UUID
	AllRoles  bool
	AgentIDs  []uuid.UUID
	AllAgents bool
	// Name, when set, keeps only scripts of that name.
	Name string
}

// List returns the scripts in the filter's scopes, by scope then name.
func (s *Store) List(ctx context.Context, tenantID uuid.UUID, f Filter) ([]Script, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+scriptColumns+` FROM scripts
		WHERE tenant_id = $1
		  AND ((scope_kind = 'tenant' AND scope_id = $1)
		    OR (scope_kind = 'role' AND ($2 OR scope_id = ANY($3)))
		    OR (scope_kind = 'agent' AND ($4 OR scope_id = ANY($5))))
		  AND ($6 = '' OR name = $6)
		ORDER BY scope_kind, scope_id, name`,
		tenantID, f.AllRoles, f.RoleIDs, f.AllAgents, f.AgentIDs, f.Name)
	if err != nil {
		return nil, fmt.Errorf("listing scripts: %w", err)
	}
	defer rows.Close()
	var out []Script
	for rows.Next() {
		sc, err := scanScript(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sc)
	}
	return out, rows.Err()
}

// Version returns one version of a script by id.
func (s *Store) Version(ctx context.Context, tenantID, scriptID, versionID uuid.UUID) (*Version, error) {
	return scanVersion(s.pool.QueryRow(ctx, `
		SELECT `+versionColumns+` FROM script_versions
		WHERE tenant_id = $1 AND script_id = $2 AND id = $3`, tenantID, scriptID, versionID))
}

// VersionNumber returns one version of a script by its number.
func (s *Store) VersionNumber(ctx context.Context, tenantID, scriptID uuid.UUID, number int) (*Version, error) {
	return scanVersion(s.pool.QueryRow(ctx, `
		SELECT `+versionColumns+` FROM script_versions
		WHERE tenant_id = $1 AND script_id = $2 AND version = $3`, tenantID, scriptID, number))
}

// BindCard records the approval card Kit built for a draft version, the
// hash of what the card says, and who asked. Only that card can approve
// it. Binding approves nothing: Approve also needs the card's approval
// token, and its caller checks the card still says what Kit wrote.
func (s *Store) BindCard(ctx context.Context, tenantID, scriptID, versionID, cardID uuid.UUID, reviewSHA string, by uuid.UUID, via string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE script_versions v SET card_id = $4, review_sha256 = $5, requested_by = $6, requested_via = $7
		WHERE v.tenant_id = $1 AND v.script_id = $2 AND v.id = $3 AND v.approved_at IS NULL
		  AND EXISTS (SELECT 1 FROM scripts s
		              WHERE s.tenant_id = v.tenant_id AND s.id = v.script_id AND s.draft_version_id = v.id)`,
		tenantID, scriptID, versionID, cardID, reviewSHA, by, via)
	if err != nil {
		return fmt.Errorf("binding approval card: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStale
	}
	return nil
}

// ErrNoApproval is returned by Approve on a context that carries no
// approval token: it was not reached through an approved decision card.
var ErrNoApproval = errors.New("no approval token on the context")

// ErrWrongCard is returned by Approve when the approved card is not the
// one bound to the version.
var ErrWrongCard = errors.New("that card is not the one built for this version")

// Approve makes a draft version the one that runs. It takes the card and
// the resolve token from the context, where only tools.Registry puts
// them once a person has approved a decision card, so it cannot be
// reached without one. It succeeds only for the script's current draft,
// bound to that card, whose content hash is still sha. Nothing else in
// Kit writes approved_version_id.
func (s *Store) Approve(ctx context.Context, tenantID, scriptID, versionID uuid.UUID, sha string, by uuid.UUID) error {
	cardID, resolveToken, ok := approval.FromCtx(ctx)
	if !ok {
		return ErrNoApproval
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	var bound *uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT card_id FROM script_versions
		WHERE tenant_id = $1 AND script_id = $2 AND id = $3 AND sha256 = $4 AND approved_at IS NULL
		FOR UPDATE`, tenantID, scriptID, versionID, sha).Scan(&bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStale
	}
	if err != nil {
		return fmt.Errorf("locking version: %w", err)
	}
	if bound == nil || *bound != cardID {
		return ErrWrongCard
	}
	if _, err := tx.Exec(ctx, `
		UPDATE script_versions SET approved_by = $4, approved_at = now(), resolve_token = $5
		WHERE tenant_id = $1 AND script_id = $2 AND id = $3`,
		tenantID, scriptID, versionID, by, resolveToken); err != nil {
		return fmt.Errorf("approving version: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE scripts SET approved_version_id = $3, approved_sha256 = $4, draft_version_id = NULL,
			status = 'approved', retired_at = NULL, retired_by = NULL, updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND draft_version_id = $3`,
		tenantID, scriptID, versionID, sha)
	if err != nil {
		return fmt.Errorf("approving script: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStale
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("approving: %w", err)
	}
	return nil
}

// WithdrawCard cancels a pending card Kit filed and could not finish
// setting up, so no card is left that could never do anything.
func (s *Store) WithdrawCard(ctx context.Context, tenantID, cardID uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE app_cards SET state = 'cancelled' WHERE tenant_id = $1 AND id = $2 AND state = 'pending'`, tenantID, cardID)
	if err != nil {
		return fmt.Errorf("withdrawing card: %w", err)
	}
	return nil
}

// ChannelFor reports whether a Slack channel is one configured in Kit
// for the user, for a role they hold, or for everyone; with any set, one
// configured for anybody.
func (s *Store) ChannelFor(ctx context.Context, tenantID, userID uuid.UUID, roleIDs []uuid.UUID, any bool, slackChannelID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM app_slack_channels c
			JOIN app_slack_channel_scopes cs ON cs.channel_id = c.id AND cs.tenant_id = c.tenant_id
			JOIN scopes sc ON sc.id = cs.scope_id AND sc.tenant_id = c.tenant_id
			WHERE c.tenant_id = $1 AND c.slack_channel_id = $5
			  AND ($4 OR sc.user_id = $2 OR sc.role_id = ANY($3) OR (sc.user_id IS NULL AND sc.role_id IS NULL)))`,
		tenantID, userID, roleIDs, any, slackChannelID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("checking slack channel: %w", err)
	}
	return ok, nil
}

// Retire stops a script running and pauses every job scheduled on it.
// It returns how many jobs it paused.
func (s *Store) Retire(ctx context.Context, tenantID, scriptID, by uuid.UUID) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	tag, err := tx.Exec(ctx, `
		UPDATE scripts SET status = 'retired', retired_at = now(), retired_by = $3, updated_at = now()
		WHERE tenant_id = $1 AND id = $2`, tenantID, scriptID, by)
	if err != nil {
		return 0, fmt.Errorf("retiring script: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, ErrNotFound
	}
	tag, err = tx.Exec(ctx, `
		UPDATE jobs SET status = 'inactive', claimed_at = NULL
		WHERE tenant_id = $1 AND status IN ('active', 'running')
		  AND id IN (SELECT job_id FROM script_jobs WHERE tenant_id = $1 AND script_id = $2)`,
		tenantID, scriptID)
	if err != nil {
		return 0, fmt.Errorf("pausing the script's jobs: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("retiring: %w", err)
	}
	return tag.RowsAffected(), nil
}

// CardText returns the title and body of a decision card, for checking
// that it still says what Kit wrote on it.
func (s *Store) CardText(ctx context.Context, tenantID, cardID uuid.UUID) (title, body string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT title, body FROM app_cards WHERE tenant_id = $1 AND id = $2`, tenantID, cardID).Scan(&title, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("reading approval card: %w", err)
	}
	return title, body, nil
}

// Brief is the little of a version a listing shows.
type Brief struct {
	Number      int
	Description string
}

// Briefs returns the number and description of the given versions, by
// version id, without loading their source.
func (s *Store) Briefs(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) (map[uuid.UUID]Brief, error) {
	out := map[uuid.UUID]Brief{}
	if len(versionIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, version, COALESCE(spec::jsonb->>'description', '') FROM script_versions
		WHERE tenant_id = $1 AND id = ANY($2)`, tenantID, versionIDs)
	if err != nil {
		return nil, fmt.Errorf("loading script versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var b Brief
		if err := rows.Scan(&id, &b.Number, &b.Description); err != nil {
			return nil, fmt.Errorf("reading script version: %w", err)
		}
		out[id] = b
	}
	return out, rows.Err()
}
