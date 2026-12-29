-- +goose Up
-- blocked: an instance admin has stopped the organization and closed reading too.
ALTER TABLE organization
    DROP CONSTRAINT organization_state_check,
    ADD CONSTRAINT organization_state_check CHECK (state IN ('active', 'suspended', 'blocked', 'pending_deletion'));

-- +goose Down
-- The lock waits for a change of a state and stops the next one.
LOCK TABLE organization IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM organization WHERE state = 'blocked') THEN
        RAISE EXCEPTION 'organization: blocked organizations exist; resume or suspend them before downgrade';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
ALTER TABLE organization
    DROP CONSTRAINT organization_state_check,
    ADD CONSTRAINT organization_state_check CHECK (state IN ('active', 'suspended', 'pending_deletion'));
