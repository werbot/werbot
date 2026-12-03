-- +goose Up
-- credential.kind gains api_key (stage 20): a printable token sent as an
-- Authorization header (Elasticsearch).
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key'));

-- +goose Down
DELETE FROM credential WHERE kind = 'api_key';
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert'));
