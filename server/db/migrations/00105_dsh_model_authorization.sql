-- +goose Up
CREATE TABLE dsh_browser_authorizations (
    flow_hash TEXT PRIMARY KEY CHECK (char_length(flow_hash) = 64),
    authorize_query TEXT NOT NULL CHECK (char_length(authorize_query) BETWEEN 1 AND 1024),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX dsh_browser_authorizations_expiry ON dsh_browser_authorizations (expires_at);

CREATE TABLE dsh_authorization_codes (
    code_hash TEXT PRIMARY KEY CHECK (char_length(code_hash) = 64),
    user_id TEXT NOT NULL REFERENCES accounts(user_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    pkce_challenge TEXT NOT NULL CHECK (char_length(pkce_challenge) = 43),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX dsh_authorization_codes_expiry ON dsh_authorization_codes (expires_at);
CREATE INDEX dsh_authorization_codes_user ON dsh_authorization_codes (user_id);

CREATE TABLE dsh_model_credentials (
    credential_id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE CHECK (char_length(token_hash) = 64),
    user_id TEXT NOT NULL REFERENCES accounts(user_id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at > created_at),
    revoked_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ
);
CREATE INDEX dsh_model_credentials_user ON dsh_model_credentials (user_id);

-- +goose StatementBegin
CREATE FUNCTION revoke_dsh_on_account_disable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM dsh_authorization_codes WHERE user_id = NEW.user_id;
    UPDATE dsh_model_credentials SET revoked_at = statement_timestamp()
        WHERE user_id = NEW.user_id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER revoke_dsh_on_account_disable
AFTER UPDATE OF status ON accounts
FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status AND NEW.status = 'disabled')
EXECUTE FUNCTION revoke_dsh_on_account_disable();

-- +goose Down
DROP TRIGGER revoke_dsh_on_account_disable ON accounts;
DROP FUNCTION revoke_dsh_on_account_disable();
DROP TABLE dsh_model_credentials;
DROP TABLE dsh_authorization_codes;
DROP TABLE dsh_browser_authorizations;
