-- +goose Up

-- Per-user OAuth connections from Kit to the invoicing core. Each Kit user
-- connects once (the core's own login and consent page); Kit then calls the
-- core's REST API with that user's access token instead of asserting who
-- they are. Tokens are AES-GCM encrypted with ENCRYPTION_KEY, like the
-- integrations table's token columns. Kit is a public OAuth client (PKCE,
-- no client secret), so nothing else secret is kept.

-- One connection per Kit user. The core rotates the refresh token on every
-- use and treats a second use of an old one as theft (it revokes the whole
-- session), so a refresh happens under a row lock and the new pair replaces
-- the old one in the same transaction. core_base_url is the core the tokens
-- belong to: if the workspace points Kit at another core, the row is stale.
CREATE TABLE app_invoices_user_tokens (
    tenant_id         UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    core_base_url     TEXT NOT NULL,
    client_id         TEXT NOT NULL,
    access_token      TEXT NOT NULL,
    refresh_token     TEXT NOT NULL DEFAULT '',
    access_expires_at TIMESTAMPTZ NOT NULL,
    scope             TEXT NOT NULL DEFAULT '',
    connected_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    refreshed_at      TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, user_id)
);

-- A connect in progress: the PKCE verifier (encrypted) and who started it,
-- found by the hash of the OAuth state. browser_hash binds the flow to the
-- browser that started it (a cookie), so a callback can't be completed in
-- someone else's browser. used_at makes a callback single-use.
CREATE TABLE app_invoices_oauth_flows (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    state_hash    TEXT NOT NULL,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    browser_hash  TEXT NOT NULL,
    code_verifier TEXT NOT NULL,
    client_id     TEXT NOT NULL,
    redirect_uri  TEXT NOT NULL,
    core_base_url TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at    TIMESTAMPTZ NOT NULL,
    used_at       TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, state_hash)
);

CREATE INDEX idx_app_invoices_oauth_flows_expires
    ON app_invoices_oauth_flows (tenant_id, expires_at);

-- Client ids Kit registered with a core through Dynamic Client Registration.
-- Only used when Kit's own BASE_URL is not https (local development): a
-- deployed Kit is identified by its Client ID Metadata Document URL and
-- registers nothing.
CREATE TABLE app_invoices_oauth_clients (
    tenant_id     UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    core_base_url TEXT NOT NULL,
    redirect_uri  TEXT NOT NULL,
    client_id     TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, core_base_url, redirect_uri)
);

-- +goose Down
DROP TABLE IF EXISTS app_invoices_oauth_clients;
DROP TABLE IF EXISTS app_invoices_oauth_flows;
DROP TABLE IF EXISTS app_invoices_user_tokens;
