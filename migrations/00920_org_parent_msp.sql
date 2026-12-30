-- +goose Up
-- parent_id: the organization of the managed service provider that manages this one.
-- There is one level, and a child stays a child of the same parent. A parent is not
-- deleted before its children: whoever starts a purge asks for them first.
ALTER TABLE organization
    ADD COLUMN parent_id uuid NULL REFERENCES organization (id) ON DELETE RESTRICT,
    ADD CONSTRAINT organization_parent_not_self CHECK (parent_id <> id);
CREATE INDEX organization_parent_idx ON organization (parent_id) WHERE parent_id IS NOT NULL;

-- The parent stays locked, so of two transactions that would make two levels together
-- the second one waits and sees what the first one did. That holds for READ COMMITTED,
-- as every transaction of the server. Row-level security hides the parent from
-- werbot_app, which so gives no organization a parent.
-- +goose StatementBegin
CREATE FUNCTION werbot_org_parent_check() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.parent_id IS NOT DISTINCT FROM OLD.parent_id THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.parent_id IS NOT NULL THEN
        RAISE EXCEPTION 'an organization keeps its parent' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.parent_id IS NULL THEN
        RETURN NEW;
    END IF;
    PERFORM FROM organization WHERE id = NEW.parent_id AND parent_id IS NULL FOR SHARE;
    IF NOT FOUND OR EXISTS (SELECT 1 FROM organization WHERE parent_id = NEW.id) THEN
        RAISE EXCEPTION 'organization hierarchy is one level' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER organization_parent_check BEFORE INSERT OR UPDATE OF parent_id ON organization
    FOR EACH ROW EXECUTE FUNCTION werbot_org_parent_check();

-- msp_access: whether an owner approves each entry of an admin of the parent
-- (approval), or an entry starts at once (standing).
ALTER TABLE org_setting ADD COLUMN msp_access text NOT NULL DEFAULT 'approval'
    CONSTRAINT org_setting_msp_access CHECK (msp_access IN ('approval', 'standing'));

-- msp_name: the name of the parent at the time of the request when one of its admins
-- asks, '' when it is support of the installation.
ALTER TABLE support_access_request ADD COLUMN msp_name text NOT NULL DEFAULT ''
    CONSTRAINT support_access_request_msp_name CHECK (length(msp_name) <= 128);

-- Who is no longer an owner or admin at home does not work for others as one: every
-- access of the person ends, as with the triggers of support_access_over beside it.
-- A statement that disables the membership too is left to membership_support_disabled.
CREATE CONSTRAINT TRIGGER membership_support_demoted AFTER UPDATE ON membership DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.support_request_id IS NULL AND OLD.disabled_at IS NULL AND NEW.disabled_at IS NULL
        AND OLD.role IN ('owner', 'admin') AND NEW.role NOT IN ('owner', 'admin'))
    EXECUTE FUNCTION support_access_over('requester_not_admin');

-- +goose Down
-- The lock waits for a server that is creating a child and stops the next one.
LOCK TABLE organization IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM organization WHERE parent_id IS NOT NULL) THEN
        RAISE EXCEPTION 'organization: organizations with a parent exist; delete them before downgrade';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
DROP TRIGGER membership_support_demoted ON membership;
ALTER TABLE support_access_request DROP COLUMN msp_name; -- its check goes with it
ALTER TABLE org_setting DROP COLUMN msp_access;
DROP TRIGGER organization_parent_check ON organization;
DROP FUNCTION werbot_org_parent_check();
ALTER TABLE organization DROP COLUMN parent_id; -- with its foreign key, check and index
