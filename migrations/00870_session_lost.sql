-- +goose Up
-- lost_at: when the server ended the session with gateway_lost although its gateway may
-- still run it. NULL once the gateway has said what became of the session.
ALTER TABLE session ADD COLUMN lost_at timestamptz;
-- werbot_owner has no policy on session: the rows change as werbot_system.
SET LOCAL ROLE werbot_system;
UPDATE session SET lost_at = ended_at WHERE end_reason = 'gateway_lost' AND gateway_instance_id IS NOT NULL; -- NULL: the instance is deleted
SET LOCAL ROLE werbot_owner;
CREATE INDEX session_lost_idx ON session (gateway_instance_id) WHERE lost_at IS NOT NULL;
DROP INDEX session_terminate_pending_idx;
CREATE INDEX session_terminate_pending_idx ON session (gateway_instance_id)
    WHERE terminate_requested_at IS NOT NULL AND (ended_at IS NULL OR lost_at IS NOT NULL);

-- +goose Down
DROP INDEX session_terminate_pending_idx;
CREATE INDEX session_terminate_pending_idx ON session (gateway_instance_id)
    WHERE terminate_requested_at IS NOT NULL AND ended_at IS NULL;
DROP INDEX session_lost_idx;
ALTER TABLE session DROP COLUMN lost_at;
