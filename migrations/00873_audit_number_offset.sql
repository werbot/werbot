-- +goose Up
-- xid_offset: what is added to a transaction number of this PostgreSQL cluster before it is
-- stored in audit_event, query_event and the cursors of audit_sink, and before it is compared
-- with them. A cluster counts from the start again, so after a move the numbers of the events
-- and of the cursors would be above every new one (internal/audit/xidorder.go). It is a
-- constant in the defaults of these columns, and those stay as they were while it is 0.
-- xid_cluster: the number of the cluster for which that was checked; NULL: not yet.
-- Only werbot_system writes both, as every column of this table (00761).
ALTER TABLE installation
    ADD COLUMN xid_offset bigint NOT NULL DEFAULT 0 CHECK (xid_offset >= 0),
    ADD COLUMN xid_cluster text NULL;

-- +goose Down
ALTER TABLE audit_event ALTER COLUMN xid SET DEFAULT pg_current_xact_id();
ALTER TABLE query_event ALTER COLUMN xid SET DEFAULT pg_current_xact_id();
ALTER TABLE audit_sink
    ALTER COLUMN cursor_xid SET DEFAULT pg_snapshot_xmin(pg_current_snapshot()),
    ALTER COLUMN query_cursor_xid SET DEFAULT pg_snapshot_xmin(pg_current_snapshot());
ALTER TABLE installation
    DROP COLUMN xid_cluster,
    DROP COLUMN xid_offset;
