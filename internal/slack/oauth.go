package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrdon/kit/internal/crypto"
	"github.com/mrdon/kit/internal/models"
	"github.com/mrdon/kit/internal/services"
)

var oauthScopes = []string{
	"app_mentions:read",
	"chat:write",
	// Lets the one Kit bot post under a named agent's name and icon
	// (Client.WithPersona). A workspace installed before this was added
	// has to reinstall to grant it; until then agents post as plain Kit.
	"chat:write.customize",
	"channels:read",
	"channels:history",
	"groups:read",
	"groups:history",
	"im:history",
	"im:write",
	"mpim:history",
	"files:read",
	"users:read",
	"reactions:write",
	"team:read",
}

// OAuthHandler manages the Slack OAuth install flow.
type OAuthHandler struct {
	clientID     string
	clientSecret string
	pool         *pgxpool.Pool
	encryptor    *crypto.Encryptor
	onInstall    func(ctx context.Context, tenant *models.Tenant, installerSlackID string)
}

// NewOAuthHandler creates a new OAuth handler.
func NewOAuthHandler(clientID, clientSecret string, pool *pgxpool.Pool, enc *crypto.Encryptor, onInstall func(ctx context.Context, tenant *models.Tenant, installerSlackID string)) *OAuthHandler {
	return &OAuthHandler{
		clientID:     clientID,
		clientSecret: clientSecret,
		pool:         pool,
		encryptor:    enc,
		onInstall:    onInstall,
	}
}

// HandleInstall redirects the user to Slack's OAuth authorization page.
func (h *OAuthHandler) HandleInstall(w http.ResponseWriter, r *http.Request) {
	authURL := fmt.Sprintf(
		"https://slack.com/oauth/v2/authorize?client_id=%s&scope=%s",
		url.QueryEscape(h.clientID),
		url.QueryEscape(strings.Join(oauthScopes, ",")),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

// HandleCallback processes the OAuth callback from Slack.
func (h *OAuthHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "missing code parameter", http.StatusBadRequest)
		return
	}

	// Exchange code for access token
	resp, err := h.exchangeCode(code)
	if err != nil {
		slog.Error("exchanging oauth code", "error", err)
		http.Error(w, "oauth exchange failed", http.StatusInternalServerError)
		return
	}

	if !resp.OK {
		slog.Error("oauth response not ok", "error", resp.Error)
		http.Error(w, "oauth failed: "+resp.Error, http.StatusInternalServerError)
		return
	}

	// Encrypt the bot token
	encryptedToken, err := h.encryptor.Encrypt(resp.AccessToken)
	if err != nil {
		slog.Error("encrypting bot token", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	ctx := r.Context()
	teamName := resp.Team.Name
	if teamName == "" {
		teamName = resp.Team.ID
	}

	// Call team.info for the workspace domain (used as URL slug) and the
	// custom workspace icon. Non-fatal: bad/default icons and failures
	// fall back to the team-id-derived slug and NULL icons.
	botClient := NewClient(resp.AccessToken)
	domain, iconLargeURL, iconSmallURL, err := botClient.TeamInfo(ctx)
	if err != nil {
		slog.Warn("fetching team.info", "team_id", resp.Team.ID, "error", err)
	}
	slug := models.SanitizeSlug(domain, resp.Team.ID)
	// Prefer the larger source (image_230) for both manifest slots —
	// upscaling 230 → 192/512 looks better than upscaling 132. Fall
	// back to the small source if only that's available.
	iconSource, err := fetchSlackIcon(ctx, iconLargeURL)
	if err != nil {
		slog.Warn("fetching large team icon", "team_id", resp.Team.ID, "error", err)
	}
	if len(iconSource) == 0 {
		iconSource, err = fetchSlackIcon(ctx, iconSmallURL)
		if err != nil {
			slog.Warn("fetching small team icon", "team_id", resp.Team.ID, "error", err)
		}
	}
	icon192, err := ResizePNGSquare(iconSource, 192)
	if err != nil {
		slog.Warn("resizing icon to 192", "team_id", resp.Team.ID, "error", err)
	}
	icon512, err := ResizePNGSquare(iconSource, 512)
	if err != nil {
		slog.Warn("resizing icon to 512", "team_id", resp.Team.ID, "error", err)
	}

	// Upsert tenant
	tenant, err := models.UpsertTenant(ctx, h.pool, resp.Team.ID, teamName, encryptedToken, slug, icon192, icon512)
	if err != nil {
		slog.Error("upserting tenant", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Persist the workspace subdomain so /{slug}/login can route users
	// through https://<domain>.slack.com/... — Slack's signed-out flow
	// needs the subdomain to pin the workspace, and `team=<id>` alone
	// doesn't carry the user through Slack's generic sign-in page.
	if err := models.SetTenantSlackDomain(ctx, h.pool, tenant.ID, domain); err != nil {
		slog.Warn("saving tenant slack domain", "team_id", resp.Team.ID, "error", err)
	} else {
		tenant.SlackTeamDomain = domain
	}

	// Ensure builtin roles exist for this tenant. Idempotent — safe to run on
	// every install/reinstall.
	memberRole, err := models.GetOrCreateRole(ctx, h.pool, tenant.ID, models.RoleMember, "Default role for all team members")
	if err != nil {
		slog.Warn("ensuring member role", "error", err)
	}
	if _, err := models.GetOrCreateRole(ctx, h.pool, tenant.ID, models.RoleAdmin, "Tenant administrators"); err != nil {
		slog.Warn("ensuring admin role", "error", err)
	}
	if tenant.DefaultRoleID == nil && memberRole != nil {
		_ = models.SetDefaultRole(ctx, h.pool, tenant.ID, &memberRole.ID)
	}

	// Create the installer user and grant them admin — fetch name + tz from Slack
	adminName, adminTZ := "", ""
	if info, err := botClient.GetUserInfo(ctx, resp.AuthedUser.ID); err == nil {
		adminName = info.DisplayName
		adminTZ = info.Timezone
	}
	adminUser, err := models.GetOrCreateUser(ctx, h.pool, tenant.ID, resp.AuthedUser.ID, adminName, adminTZ)
	if err != nil {
		slog.Error("creating admin user", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := services.NewRoleService(h.pool).GrantInstallerAdmin(ctx, tenant.ID, adminUser.ID); err != nil {
		slog.Warn("assigning admin role to installer", "error", err)
	}

	slog.Info("oauth install complete",
		"team_id", resp.Team.ID,
		"team_name", teamName,
		"installer", resp.AuthedUser.ID,
	)

	// Trigger post-install onboarding
	if h.onInstall != nil {
		go h.onInstall(context.Background(), tenant, resp.AuthedUser.ID)
	}

	http.Redirect(w, r, "/"+tenant.Slug+"/", http.StatusSeeOther)
}

type oauthResponse struct {
	OK          bool   `json:"ok"`
	Error       string `json:"error"`
	AccessToken string `json:"access_token"`
	Team        struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"team"`
	AuthedUser struct {
		ID string `json:"id"`
	} `json:"authed_user"`
}

func (h *OAuthHandler) exchangeCode(code string) (*oauthResponse, error) {
	data := url.Values{
		"client_id":     {h.clientID},
		"client_secret": {h.clientSecret},
		"code":          {code},
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.PostForm("https://slack.com/api/oauth.v2.access", data)
	if err != nil {
		return nil, fmt.Errorf("posting to slack: %w", err)
	}
	defer resp.Body.Close()

	var result oauthResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	return &result, nil
}
