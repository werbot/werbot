-- +goose Up
-- state: whether an organization works (active), only shows its data
-- (suspended) or waits for its purge (pending_deletion, at purge_after at the
-- earliest). deleted_by: the owner who asked for the deletion; NULL when an
-- instance admin did or that account is gone. purge_started_at: the purge has
-- begun, so nothing brings the organization back.
-- internal/platform/orgstate names the states, internal/orglife changes them.
ALTER TABLE organization
    ADD COLUMN state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'suspended', 'pending_deletion')),
    ADD COLUMN purge_after timestamptz NULL,
    ADD COLUMN deleted_by uuid NULL REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN purge_started_at timestamptz NULL,
    ADD CONSTRAINT organization_purge_after CHECK ((state = 'pending_deletion') = (purge_after IS NOT NULL)),
    ADD CONSTRAINT organization_purge_started CHECK (purge_started_at IS NULL OR state = 'pending_deletion');
CREATE INDEX organization_purge ON organization (purge_after) WHERE state = 'pending_deletion';
-- Deleting an account, a gateway, an instance or a tool call clears it in its
-- sessions: a purge deletes many of them and must not read every session for each.
CREATE INDEX session_user_idx ON session (user_id) WHERE user_id IS NOT NULL;
CREATE INDEX session_gateway_idx ON session (gateway_id) WHERE gateway_id IS NOT NULL;
CREATE INDEX session_instance_idx ON session (gateway_instance_id) WHERE gateway_instance_id IS NOT NULL;
CREATE INDEX session_tool_call_idx ON session (tool_call_id) WHERE tool_call_id IS NOT NULL;

-- +goose Down
-- The lock waits for a change of a state and stops the next one.
LOCK TABLE organization IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM organization WHERE state <> 'active') THEN
        RAISE EXCEPTION 'organization: suspended or deleted organizations exist; resume them before downgrade';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
DROP INDEX session_tool_call_idx;
DROP INDEX session_instance_idx;
DROP INDEX session_gateway_idx;
DROP INDEX session_user_idx;
DROP INDEX organization_purge;
ALTER TABLE organization
    DROP CONSTRAINT organization_purge_started,
    DROP CONSTRAINT organization_purge_after,
    DROP COLUMN purge_started_at,
    DROP COLUMN deleted_by,
    DROP COLUMN purge_after,
    DROP COLUMN state;
