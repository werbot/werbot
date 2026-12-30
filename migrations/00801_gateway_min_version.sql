-- +goose Up
-- The oldest gateway version (X.Y.Z) the server accepts; '' leaves the choice
-- to the server. Only the operator changes it, by SQL.
ALTER TABLE installation ADD COLUMN gateway_min_version text NOT NULL DEFAULT ''
    CHECK (gateway_min_version = '' OR gateway_min_version ~ '^[0-9]+\.[0-9]+\.[0-9]+$');

-- +goose Down
ALTER TABLE installation DROP COLUMN gateway_min_version;
