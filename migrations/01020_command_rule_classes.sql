-- +goose Up
-- Command rules and class rules gain admin (К2). The list is the full track
-- list, so migrations of the track apply in any order.
ALTER TABLE command_rule
    DROP CONSTRAINT command_rule_classes_check,
    ADD CONSTRAINT command_rule_classes_check CHECK (cardinality(classes) > 0 AND classes <@ ARRAY['read', 'write', 'destructive', 'privilege', 'secrets', 'egress', 'opaque',
        'admin', 'discovery', 'write-dryrun', 'file-transfer', 'port-forward', 'proxy', 'exec', 'read-logs', 'build', 'action']::text[]);
ALTER TABLE command_class_rule
    DROP CONSTRAINT command_class_rule_classes_check,
    ADD CONSTRAINT command_class_rule_classes_check CHECK (cardinality(classes) > 0 AND classes <@ ARRAY['read', 'write', 'destructive', 'privilege', 'secrets', 'egress', 'opaque',
        'admin', 'discovery', 'write-dryrun', 'file-transfer', 'port-forward', 'proxy', 'exec', 'read-logs', 'build', 'action']::text[]);

-- +goose Down
-- The CHECKs keep the track list: other track migrations may use its classes.
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') AND to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        IF pg_has_role(session_user, 'werbot_system', 'SET') THEN
            EXECUTE 'SET LOCAL ROLE werbot_system';
        END IF;
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM command_rule WHERE classes <@ ARRAY['admin']::text[];
UPDATE command_rule SET classes = array_remove(classes, 'admin') WHERE 'admin' = ANY(classes);
DELETE FROM command_class_rule WHERE classes <@ ARRAY['admin']::text[];
UPDATE command_class_rule SET classes = array_remove(classes, 'admin') WHERE 'admin' = ANY(classes);
