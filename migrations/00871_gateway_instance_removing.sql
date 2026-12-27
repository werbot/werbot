-- +goose Up
-- The sessions without a real end: every heartbeat looks whether it names a recent one.
CREATE INDEX session_gateway_lost_idx ON session (gateway_instance_id, ended_at) WHERE end_reason = 'gateway_lost';
-- removing_at: when somebody began to remove the instance. It takes no new session while
-- this is younger than 30 seconds: a removal that a server did not finish ends by itself.
ALTER TABLE gateway_instance ADD COLUMN removing_at timestamptz;

-- +goose Down
DROP INDEX session_gateway_lost_idx;
ALTER TABLE gateway_instance DROP COLUMN removing_at;
