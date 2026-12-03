-- +goose Up
-- +goose StatementBegin
-- werbot_month_partitions creates the missing monthly (UTC) partitions of
-- parent that cover from_ts … to_ts, named <parent>_YYYYMM. LIKE + ATTACH holds
-- only SHARE UPDATE EXCLUSIVE on the parent, so readers and writers go on;
-- PARTITION OF would take ACCESS EXCLUSIVE.
CREATE FUNCTION werbot_month_partitions(parent text, from_ts timestamptz, to_ts timestamptz) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    m timestamp := date_trunc('month', from_ts AT TIME ZONE 'UTC');
    part text;
BEGIN
    WHILE m <= to_ts AT TIME ZONE 'UTC' LOOP
        part := parent || '_' || to_char(m, 'YYYYMM');
        IF to_regclass(part) IS NULL THEN
            EXECUTE format('CREATE TABLE %I (LIKE %I INCLUDING DEFAULTS INCLUDING CONSTRAINTS)', part, parent);
            EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',
                parent, part, m AT TIME ZONE 'UTC', (m + interval '1 month') AT TIME ZONE 'UTC');
        END IF;
        m := m + interval '1 month';
    END LOOP;
END $$;
-- +goose StatementEnd

-- Writers of other replicas queue behind the lock and resolve audit_event
-- again after COMMIT, landing in the partitioned table.
LOCK TABLE audit_event IN ACCESS EXCLUSIVE MODE;
ALTER TABLE audit_event RENAME TO audit_event_legacy;
-- +goose StatementBegin
DO $$
DECLARE i text;
BEGIN
    FOR i IN SELECT c.relname FROM pg_index x JOIN pg_class c ON c.oid = x.indexrelid
             WHERE x.indrelid = 'audit_event_legacy'::regclass LOOP
        EXECUTE format('ALTER INDEX %I RENAME TO %I', i, i || '_legacy');
    END LOOP;
END $$;
-- +goose StatementEnd

-- xid is the writing transaction's id: the export cursor reads below the
-- oldest running transaction in (xid, id) order, so no commit is skipped.
CREATE TABLE audit_event (
    id uuid NOT NULL DEFAULT uuidv7(),
    org_id uuid REFERENCES organization(id) ON DELETE CASCADE,
    actor_user_id uuid,
    actor_kind text NOT NULL CHECK (actor_kind IN ('user', 'gateway', 'system')),
    action text NOT NULL CHECK (action <> ''),
    target_type text NOT NULL DEFAULT '', target_id text NOT NULL DEFAULT '',
    ip inet, data jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
SELECT werbot_month_partitions('audit_event',
    coalesce((SELECT min(created_at) FROM audit_event_legacy), now()),
    greatest((SELECT max(created_at) FROM audit_event_legacy), now()) + interval '3 months');

-- Copied rows get this migration's xid, below every later one; id (uuidv7)
-- orders them. Month bounds are computed in UTC timestamps, so a DST shift of
-- the session time zone cannot overlap or gap two months.
-- +goose StatementBegin
DO $$
DECLARE
    m timestamp;
    copied bigint;
    total bigint;
BEGIN
    FOR m IN SELECT generate_series(date_trunc('month', min(created_at) AT TIME ZONE 'UTC'),
                                    max(created_at) AT TIME ZONE 'UTC', interval '1 month')
             FROM audit_event_legacy LOOP
        INSERT INTO audit_event (id, org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at)
        SELECT id, org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at
        FROM audit_event_legacy
        WHERE created_at >= m AT TIME ZONE 'UTC' AND created_at < (m + interval '1 month') AT TIME ZONE 'UTC'
        ORDER BY id;
    END LOOP;
    SELECT count(*) INTO copied FROM audit_event;
    SELECT count(*) INTO total FROM audit_event_legacy;
    IF copied <> total THEN
        RAISE EXCEPTION 'audit_event migration lost rows: % of %', copied, total;
    END IF;
END $$;
-- +goose StatementEnd

-- Indexes are built after the copy; names and definitions as before (00002, 00163).
CREATE INDEX audit_event_org_created_idx ON audit_event (org_id, created_at DESC);
CREATE INDEX audit_event_agent_run_idx ON audit_event (org_id, (data->>'agent_run_id'), created_at)
    WHERE action = 'session.deny' AND data ? 'agent_run_id';
CREATE INDEX audit_event_org_xid_idx ON audit_event (org_id, xid, id);
DROP TABLE audit_event_legacy;
ANALYZE audit_event;

-- +goose Down
LOCK TABLE audit_event IN ACCESS EXCLUSIVE MODE;
ALTER TABLE audit_event RENAME TO audit_event_partitioned;
ALTER INDEX audit_event_pkey RENAME TO audit_event_partitioned_pkey;
CREATE TABLE audit_event (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid REFERENCES organization(id) ON DELETE CASCADE,
    actor_user_id uuid,
    actor_kind text NOT NULL CHECK (actor_kind IN ('user', 'gateway', 'system')),
    action text NOT NULL CHECK (action <> ''),
    target_type text NOT NULL DEFAULT '', target_id text NOT NULL DEFAULT '',
    ip inet, data jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO audit_event (id, org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at)
SELECT id, org_id, actor_user_id, actor_kind, action, target_type, target_id, ip, data, created_at
FROM audit_event_partitioned ORDER BY id;
DROP TABLE audit_event_partitioned;
CREATE INDEX audit_event_org_created_idx ON audit_event (org_id, created_at DESC);
CREATE INDEX audit_event_agent_run_idx ON audit_event (org_id, (data->>'agent_run_id'), created_at)
    WHERE action = 'session.deny' AND data ? 'agent_run_id';
DROP FUNCTION werbot_month_partitions(text, timestamptz, timestamptz);
