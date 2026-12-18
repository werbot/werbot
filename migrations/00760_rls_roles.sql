-- +goose Up
-- Row-level security groundwork (stage 42). db.EnsureRoles has created the
-- roles werbot_owner, werbot_app, werbot_system and given werbot_owner every
-- object of public; this runs as werbot_owner. werbot_app and werbot_system
-- get DML on every table and sequence, now and on what werbot_owner creates
-- later, never TRUNCATE. The functions below put row-level security on a
-- table (00761 and module migrations call them); only werbot_owner runs them.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO werbot_app, werbot_system;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO werbot_app, werbot_system;
ALTER DEFAULT PRIVILEGES FOR ROLE werbot_owner IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO werbot_app, werbot_system;
ALTER DEFAULT PRIVILEGES FOR ROLE werbot_owner IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO werbot_app, werbot_system;

-- werbot_org_rls: werbot_app sees and writes the rows of the organization in
-- werbot.org_id (none when it is empty); werbot_system every row.
-- +goose StatementBegin
CREATE FUNCTION werbot_org_rls(tbl regclass) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY', tbl);
    EXECUTE format('DROP POLICY IF EXISTS org_isolation ON %s', tbl);
    EXECUTE format('DROP POLICY IF EXISTS system_all ON %s', tbl);
    EXECUTE format($p$CREATE POLICY org_isolation ON %s TO werbot_app
        USING (org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid)
        WITH CHECK (org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid)$p$, tbl);
    EXECUTE format('CREATE POLICY system_all ON %s TO werbot_system USING (true) WITH CHECK (true)', tbl);
END $$;
-- +goose StatementEnd

-- werbot_user_rls: werbot_app reads the rows of the user in werbot.user_id
-- and of members of the organization in werbot.org_id, and writes only the
-- user's own rows; col is the user column (id for users). The membership
-- subquery names the outer column by its table, never bare.
-- +goose StatementBegin
CREATE FUNCTION werbot_user_rls(tbl regclass, col name DEFAULT 'user_id') RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY', tbl);
    EXECUTE format('DROP POLICY IF EXISTS user_read ON %s', tbl);
    EXECUTE format('DROP POLICY IF EXISTS user_write ON %s', tbl);
    EXECUTE format('DROP POLICY IF EXISTS system_all ON %s', tbl);
    EXECUTE format($p$CREATE POLICY user_read ON %1$s FOR SELECT TO werbot_app
        USING (%2$I = NULLIF(current_setting('werbot.user_id', true), '')::uuid
            OR EXISTS (SELECT 1 FROM membership m WHERE m.user_id = %1$s.%2$I
                AND m.org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid))$p$, tbl, col);
    EXECUTE format($p$CREATE POLICY user_write ON %1$s TO werbot_app
        USING (%2$I = NULLIF(current_setting('werbot.user_id', true), '')::uuid)
        WITH CHECK (%2$I = NULLIF(current_setting('werbot.user_id', true), '')::uuid)$p$, tbl, col);
    EXECUTE format('CREATE POLICY system_all ON %s TO werbot_system USING (true) WITH CHECK (true)', tbl);
END $$;
-- +goose StatementEnd

-- werbot_system_rls: only werbot_system sees or writes the table.
-- +goose StatementBegin
CREATE FUNCTION werbot_system_rls(tbl regclass) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY', tbl);
    EXECUTE format('DROP POLICY IF EXISTS system_all ON %s', tbl);
    EXECUTE format('CREATE POLICY system_all ON %s TO werbot_system USING (true) WITH CHECK (true)', tbl);
END $$;
-- +goose StatementEnd

-- werbot_rls_off drops every policy of tbl and turns row-level security off
-- (Down migrations of the core and the modules).
-- +goose StatementBegin
CREATE FUNCTION werbot_rls_off(tbl regclass) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    p name;
BEGIN
    FOR p IN SELECT polname FROM pg_policy WHERE polrelid = tbl LOOP
        EXECUTE format('DROP POLICY %I ON %s', p, tbl);
    END LOOP;
    EXECUTE format('ALTER TABLE %s NO FORCE ROW LEVEL SECURITY, DISABLE ROW LEVEL SECURITY', tbl);
END $$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION werbot_org_rls(regclass), werbot_user_rls(regclass, name),
    werbot_system_rls(regclass), werbot_rls_off(regclass) FROM PUBLIC;

-- werbot_month_partitions (00400) runs as its owner for werbot_system only,
-- refuses any parent but audit_event and query_event, and puts the
-- organization policies on each partition it attaches. Names are qualified:
-- pg_catalog leads the fixed search_path, so it is the creation schema.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION werbot_month_partitions(parent text, from_ts timestamptz, to_ts timestamptz) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    m timestamp := date_trunc('month', from_ts AT TIME ZONE 'UTC');
    part text;
BEGIN
    IF parent NOT IN ('audit_event', 'query_event') THEN
        RAISE EXCEPTION 'werbot_month_partitions: unknown parent %', parent;
    END IF;
    WHILE m <= to_ts AT TIME ZONE 'UTC' LOOP
        part := parent || '_' || to_char(m, 'YYYYMM');
        IF to_regclass(format('public.%I', part)) IS NULL THEN
            EXECUTE format('CREATE TABLE public.%I (LIKE public.%I INCLUDING DEFAULTS INCLUDING CONSTRAINTS)', part, parent);
            EXECUTE format('ALTER TABLE public.%I ATTACH PARTITION public.%I FOR VALUES FROM (%L) TO (%L)',
                parent, part, m AT TIME ZONE 'UTC', (m + interval '1 month') AT TIME ZONE 'UTC');
            PERFORM werbot_org_rls(format('public.%I', part)::regclass);
        END IF;
        m := m + interval '1 month';
    END LOOP;
END $$;
-- +goose StatementEnd

-- werbot_drop_month_partition drops a monthly table of audit_event or
-- query_event: a partition attached to its parent, or one detached before
-- (audit retention detaches concurrently first). Anything else is refused.
-- +goose StatementBegin
CREATE FUNCTION werbot_drop_month_partition(part text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    parent text := substring(part FROM '^(audit_event|query_event)_[0-9]{6}$');
    rel regclass;
BEGIN
    SELECT c.oid INTO rel FROM pg_class c
    WHERE parent IS NOT NULL AND c.relnamespace = 'public'::regnamespace AND c.relname = part
      AND (EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent
                   WHERE i.inhrelid = c.oid AND p.relname = parent AND p.relnamespace = 'public'::regnamespace)
           OR (c.relkind = 'r' AND NOT EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhrelid = c.oid)));
    IF rel IS NULL THEN
        RAISE EXCEPTION 'werbot_drop_month_partition: not a partition %', part;
    END IF;
    EXECUTE format('DROP TABLE %s', rel);
END $$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION werbot_month_partitions(text, timestamptz, timestamptz), werbot_drop_month_partition(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION werbot_month_partitions(text, timestamptz, timestamptz), werbot_drop_month_partition(text) TO werbot_system;

-- +goose Down
SELECT werbot_rls_off(i.inhrelid::regclass) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
WHERE i.inhparent IN ('audit_event'::regclass, 'query_event'::regclass) AND c.relrowsecurity;
DROP FUNCTION werbot_drop_month_partition(text);
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION werbot_month_partitions(parent text, from_ts timestamptz, to_ts timestamptz) RETURNS void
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
REVOKE ALL ON FUNCTION werbot_month_partitions(text, timestamptz, timestamptz) FROM werbot_system;
GRANT EXECUTE ON FUNCTION werbot_month_partitions(text, timestamptz, timestamptz) TO PUBLIC;
DROP FUNCTION werbot_rls_off(regclass);
DROP FUNCTION werbot_system_rls(regclass);
DROP FUNCTION werbot_user_rls(regclass, name);
DROP FUNCTION werbot_org_rls(regclass);
ALTER DEFAULT PRIVILEGES FOR ROLE werbot_owner IN SCHEMA public
    REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM werbot_app, werbot_system;
ALTER DEFAULT PRIVILEGES FOR ROLE werbot_owner IN SCHEMA public
    REVOKE USAGE, SELECT ON SEQUENCES FROM werbot_app, werbot_system;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM werbot_app, werbot_system;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM werbot_app, werbot_system;
