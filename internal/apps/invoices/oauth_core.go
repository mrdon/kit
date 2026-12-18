package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The core's OAuth authorization server. Kit is a public client: PKCE S256,
// no client secret. Paths are the core's fixed ones (its RFC 8414 metadata
// at /.well-known/oauth-authorization-server names the same endpoints).
const (
	corePathAuthorize = "/oauth/authorize"
	corePathToken     = "/oauth/token"
	corePathRevoke    = "/oauth/revoke"
	corePathRegister  = "/oauth/register"

	// oauthScope asks for a refresh token as well as the core's one coarse
	// scope; what the user may actually do is their consent and the grant.
	oauthScope = "invoices offline_access"
	// oauthAgent names Kit's agent inside the core's OAuth integration
	// (the core labels it "kit/<agent> (<user email>)").
	oauthAgent = "kit"
	// oauthClientName is what the core shows on its consent page.
	oauthClientName = "Kit"
)

// restResource is the RFC 8707 resource Kit's tokens are bound to: the
// core's REST API. The core refuses REST calls with a token for /mcp.
func restResource(coreBaseURL string) string { return coreBase(coreBaseURL) + "/v1" }

// coreBase normalises a configured core URL (with or without /v1).
func coreBase(raw string) string {
	b := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.TrimSuffix(b, "/v1")
}

// tokenAnswer is the core's token endpoint response.
type tokenAnswer struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// oauthError is a refusal from the token endpoint. invalid_grant means the
// grant is dead (revoked, expired, reused): the user must connect again.
type oauthError struct {
	Status int
	Code   string
	Desc   string
}

func (e *oauthError) Error() string {
	return fmt.Sprintf("invoicing core OAuth: %s (HTTP %d): %s", e.Code, e.Status, e.Desc)
}

// grantDead reports whether err means the stored grant can never work
// again.
func grantDead(err error) bool {
	var oe *oauthError
	return errors.As(err, &oe) && (oe.Code == "invalid_grant" || oe.Code == "invalid_client" || oe.Code == "unauthorized_client")
}

const oauthTimeout = 15 * time.Second

func (a *App) oauthHTTP() *http.Client {
	if a.httpClient != nil {
		return a.httpClient
	}
	return &http.Client{Timeout: oauthTimeout}
}

// postForm posts to one of the core's OAuth endpoints. The body carries
// codes and tokens, so neither it nor the response is ever logged.
func (a *App) postForm(ctx context.Context, endpoint string, form url.Values) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, fmt.Errorf("building OAuth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kit-invoices/1")
	resp, err := a.oauthHTTP().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("calling the invoicing core's OAuth endpoint: %w", redactTransport(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, nil, fmt.Errorf("reading OAuth response: %w", err)
	}
	return resp.StatusCode, body, nil
}

// tokenRequest calls the token endpoint (code exchange or refresh).
func (a *App) tokenRequest(ctx context.Context, coreBaseURL string, form url.Values) (*tokenAnswer, error) {
	form.Set("resource", restResource(coreBaseURL))
	status, body, err := a.postForm(ctx, coreBase(coreBaseURL)+corePathToken, form)
	if err != nil {
		return nil, err
	}
	var ans tokenAnswer
	_ = json.Unmarshal(body, &ans)
	if status != http.StatusOK || ans.AccessToken == "" {
		code := ans.Error
		if code == "" {
			code = "unexpected_response"
		}
		return nil, &oauthError{Status: status, Code: code, Desc: ans.ErrorDescription}
	}
	return &ans, nil
}

// exchangeCode trades an authorization code for tokens.
func (a *App) exchangeCode(ctx context.Context, f *oauthFlow, code string) (*tokenAnswer, error) {
	return a.tokenRequest(ctx, f.CoreBaseURL, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {f.RedirectURI},
		"client_id": {f.ClientID}, "code_verifier": {f.CodeVerifier},
	})
}

// refreshGrant rotates a refresh token.
func (a *App) refreshGrant(ctx context.Context, row *userTokenRow) (*tokenAnswer, error) {
	return a.tokenRequest(ctx, row.CoreBaseURL, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {row.RefreshToken}, "client_id": {row.ClientID},
	})
}

// revokeAtCore revokes a token (RFC 7009). Revoking the refresh token ends
// the whole session at the core: its access tokens and its session grant.
func (a *App) revokeAtCore(ctx context.Context, coreBaseURL, clientID, token string) error {
	if token == "" {
		return nil
	}
	status, _, err := a.postForm(ctx, coreBase(coreBaseURL)+corePathRevoke,
		url.Values{"token": {token}, "client_id": {clientID}})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("the invoicing core refused the revocation (HTTP %d)", status)
	}
	return nil
}

// registerClient registers Kit with the core through Dynamic Client
// Registration (development only: a Kit without https can't serve a Client
// ID Metadata Document the core will fetch).
func (a *App) registerClient(ctx context.Context, coreBaseURL, redirectURI string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"client_name": oauthClientName, "redirect_uris": []string{redirectURI},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, coreBase(coreBaseURL)+corePathRegister,
		strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("building registration: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.oauthHTTP().Do(req)
	if err != nil {
		return "", fmt.Errorf("registering Kit with the invoicing core: %w", redactTransport(err))
	}
	defer resp.Body.Close()
	var out struct {
		ClientID         string `json:"client_id"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out)
	if resp.StatusCode != http.StatusCreated || out.ClientID == "" {
		return "", fmt.Errorf("the invoicing core refused Kit's registration (HTTP %d): %s", resp.StatusCode, out.ErrorDescription)
	}
	return out.ClientID, nil
}

// expiresAt turns expires_in into a time, with a small margin.
func (a *App) expiresAt(ans *tokenAnswer) time.Time {
	secs := ans.ExpiresIn
	if secs <= 0 {
		secs = 300
	}
	return a.now().Add(time.Duration(secs) * time.Second)
}
