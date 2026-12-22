-- +goose Up
-- Connectors track (К4): the warnings of the last resource check and the
-- version the target reported to it, as each gateway instance sent them.
ALTER TABLE resource_health ADD COLUMN warnings text[] NOT NULL DEFAULT '{}', ADD COLUMN version text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE resource_health DROP COLUMN warnings, DROP COLUMN version;
