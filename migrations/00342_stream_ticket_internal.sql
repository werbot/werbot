-- +goose Up
-- Internal entry for agent runs: exec runs command, stream opens target, both
-- on resource and bound to one run. tool_call_id has no foreign key: a ticket
-- lives 30s and the gateway checks the call against the run itself.
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check, DROP CONSTRAINT stream_ticket_check,
    ADD COLUMN agent_run_id uuid,
    ADD COLUMN command text,
    ADD COLUMN target text,
    ADD COLUMN tool_call_id uuid,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web', 'exec', 'stream')),
    ADD CONSTRAINT stream_ticket_check CHECK (
        (mode = 'observe') = (session_id IS NOT NULL)
        AND (mode <> 'observe') = (resource_id IS NOT NULL)
        AND (mode = 'exec') = (command IS NOT NULL)
        AND (mode IN ('exec', 'stream')) = (agent_run_id IS NOT NULL)),
    ADD FOREIGN KEY (agent_run_id, org_id) REFERENCES agent_run(id, org_id) ON DELETE CASCADE;

-- +goose Down
DELETE FROM stream_ticket WHERE mode IN ('exec', 'stream');
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check, DROP CONSTRAINT stream_ticket_check,
    DROP COLUMN tool_call_id, DROP COLUMN target, DROP COLUMN command, DROP COLUMN agent_run_id,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web')),
    ADD CONSTRAINT stream_ticket_check CHECK ((mode = 'observe') = (session_id IS NOT NULL) AND (mode = 'web') = (resource_id IS NOT NULL));
