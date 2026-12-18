-- +goose Up
-- River jobs carry their organization in the org_id key of their args; the
-- worker middleware (internal/tenancy) cancels an organization job without
-- it. notify.channel jobs queued before stage 42 hold it only in n.OrgID:
-- copy it for every job not finished yet (a job without n.OrgID gets a null
-- org_id and is cancelled). audit.export, querylog.ingest and recording.lock
-- carry org_id already. A database River has not migrated yet has no jobs.
-- river_job has no row-level security: the update runs as werbot_owner.
-- +goose StatementBegin
DO $$
BEGIN
    IF to_regclass('river_job') IS NULL THEN
        RETURN;
    END IF;
    UPDATE river_job
       SET args = args || jsonb_build_object('org_id', args->'n'->'OrgID')
     WHERE kind = 'notify.channel'
       AND state NOT IN ('completed', 'cancelled', 'discarded')
       AND NOT args ? 'org_id';
END $$;
-- +goose StatementEnd

-- +goose Down
-- Down changes no data: the org_id key stays, workers before stage 42 ignore it.
