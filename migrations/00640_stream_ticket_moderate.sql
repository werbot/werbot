-- +goose Up
-- moderate: a moderator joins the live session session_id through the
-- gateway running it; like observe it names a session and no resource.
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check, DROP CONSTRAINT stream_ticket_check,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web', 'exec', 'stream', 'moderate')),
    ADD CONSTRAINT stream_ticket_check CHECK (
        (mode IN ('observe', 'moderate')) = (session_id IS NOT NULL)
        AND (mode IN ('web', 'exec', 'stream')) = (resource_id IS NOT NULL)
        AND (mode = 'exec') = (command IS NOT NULL)
        AND (mode IN ('exec', 'stream')) = (agent_run_id IS NOT NULL));

-- +goose Down
DELETE FROM stream_ticket WHERE mode = 'moderate';
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check, DROP CONSTRAINT stream_ticket_check,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web', 'exec', 'stream')),
    ADD CONSTRAINT stream_ticket_check CHECK (
        (mode = 'observe') = (session_id IS NOT NULL)
        AND (mode <> 'observe') = (resource_id IS NOT NULL)
        AND (mode = 'exec') = (command IS NOT NULL)
        AND (mode IN ('exec', 'stream')) = (agent_run_id IS NOT NULL));
