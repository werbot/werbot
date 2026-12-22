-- +goose Up
-- Bindings go with the member or the team they name also when a foreign key
-- deletes the membership (a deleted account). The foreign key deletes as the
-- table owner past row-level security, and only a BEFORE trigger runs inside
-- that deletion: AFTER, the same function found no binding, because
-- werbot_owner has no policy on access_binding. The search_path of every
-- trigger function is fixed: a temporary table or function of the calling
-- session must not stand in for one of Werbot.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION access_binding_drop_member() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    DELETE FROM access_binding
     WHERE org_id = OLD.org_id AND subject_type = 'user' AND subject_id = OLD.user_id;
    RETURN OLD;
END $$;

CREATE OR REPLACE FUNCTION access_binding_drop_team() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    DELETE FROM access_binding
     WHERE org_id = OLD.org_id AND subject_type = 'team' AND subject_id = OLD.id;
    RETURN OLD;
END $$;
-- +goose StatementEnd
ALTER FUNCTION werbot_notify_org_changed() SET search_path = pg_catalog, public, pg_temp;

CREATE OR REPLACE TRIGGER membership_drop_bindings BEFORE DELETE ON membership
    FOR EACH ROW EXECUTE FUNCTION access_binding_drop_member();
CREATE OR REPLACE TRIGGER team_drop_bindings BEFORE DELETE ON team
    FOR EACH ROW EXECUTE FUNCTION access_binding_drop_team();

-- What accounts deleted since 00761 left behind: bindings whose user is no
-- member of their organization or whose team is not there. They gave no access.
-- werbot_owner has no policy on these tables, so werbot_system deletes.
SET LOCAL ROLE werbot_system;
DELETE FROM access_binding b
 WHERE (b.subject_type = 'user' AND NOT EXISTS
        (SELECT 1 FROM membership m WHERE m.org_id = b.org_id AND m.user_id = b.subject_id))
    OR (b.subject_type = 'team' AND NOT EXISTS
        (SELECT 1 FROM team t WHERE t.org_id = b.org_id AND t.id = b.subject_id));
SET LOCAL ROLE werbot_owner;

-- Deleting a resource or an approval clears these columns: without an index
-- every deleted row reads the whole table. Each build blocks writes to its
-- table until the migration commits.
CREATE INDEX session_resource_idx ON session (resource_id) WHERE resource_id IS NOT NULL;
CREATE INDEX access_grant_approval_idx ON access_grant (approval_id) WHERE approval_id IS NOT NULL;

-- +goose Down
DROP INDEX access_grant_approval_idx;
DROP INDEX session_resource_idx;
CREATE OR REPLACE TRIGGER team_drop_bindings AFTER DELETE ON team
    FOR EACH ROW EXECUTE FUNCTION access_binding_drop_team();
CREATE OR REPLACE TRIGGER membership_drop_bindings AFTER DELETE ON membership
    FOR EACH ROW EXECUTE FUNCTION access_binding_drop_member();
ALTER FUNCTION werbot_notify_org_changed() RESET search_path;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION access_binding_drop_team() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM access_binding
     WHERE org_id = OLD.org_id AND subject_type = 'team' AND subject_id = OLD.id;
    RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION access_binding_drop_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM access_binding
     WHERE org_id = OLD.org_id AND subject_type = 'user' AND subject_id = OLD.user_id;
    RETURN NULL;
END $$;
-- +goose StatementEnd
