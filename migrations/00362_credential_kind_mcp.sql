-- +goose Up
-- credential.kind gains headers (a JSON object of HTTP headers sent upstream)
-- and oauth_client_secret (never leaves the server) for mcp resources (stage 22).
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key', 'headers', 'oauth_client_secret'));

-- +goose Down
DELETE FROM credential WHERE kind IN ('headers', 'oauth_client_secret');
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key'));
