-- +goose Up
-- purge_report: who asked for the deletion of an organization and when, what
-- its purge has done and what it leaves, for the next run and for the event
-- organization.purged. The rows that show it are gone by then. internal/orglife
-- (purgeReport) reads and writes it.
ALTER TABLE organization ADD COLUMN purge_report jsonb NULL;

-- +goose Down
-- The lock waits for the start of a purge and stops the next one.
LOCK TABLE organization IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM organization WHERE purge_started_at IS NOT NULL) THEN
        RAISE EXCEPTION 'organization: a purge has begun, and only purge_report names what it leaves; let it end before downgrade';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
ALTER TABLE organization DROP COLUMN purge_report;
