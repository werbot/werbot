-- +goose Up
-- WORM recordings: the store version of every chunk and of the manifest
-- object, and the time a retention rule keeps the recording until.
ALTER TABLE recording
    ADD COLUMN chunk_versions text[] NOT NULL DEFAULT '{}',
    ADD COLUMN manifest_version text,
    ADD COLUMN retain_until timestamptz;
CREATE INDEX recording_retain_until ON recording (retain_until) WHERE retain_until IS NOT NULL;

-- +goose Down
DROP INDEX recording_retain_until;
ALTER TABLE recording
    DROP COLUMN retain_until,
    DROP COLUMN manifest_version,
    DROP COLUMN chunk_versions;
