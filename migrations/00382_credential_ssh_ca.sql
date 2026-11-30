-- +goose Up
-- credential.kind gains ssh_ca (stage 23): no stored value, the gateway signs
-- in with a per-session certificate of the organization's target CA.
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key', 'headers', 'oauth_client_secret', 'ssh_ca'));

-- +goose Down
DELETE FROM credential WHERE kind = 'ssh_ca';
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key', 'headers', 'oauth_client_secret'));
