-- +goose Up
-- gateway.relay: clients may reach the SSH input of the pool through the
-- server (GET /v1/ssh/{pool_id}). It stays off for existing pools, so an
-- upgrade opens no new way to a gateway; new pools have it on.
ALTER TABLE gateway ADD COLUMN relay boolean NOT NULL DEFAULT false;
ALTER TABLE gateway ALTER COLUMN relay SET DEFAULT true;
-- session.transport relay: the client came through the relay of the server.
ALTER TABLE session DROP CONSTRAINT session_transport_check,
    ADD CONSTRAINT session_transport_check CHECK (transport IN ('tcp', 'ws', 'internal', 'relay')) NOT VALID;
ALTER TABLE session VALIDATE CONSTRAINT session_transport_check;
-- relay: an SSH connection to a pool. stream_ticket_check stays: it already
-- refuses a relay ticket with a session, resource, command or agent run.
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web', 'exec', 'stream', 'moderate', 'relay'));

-- +goose Down
-- werbot_owner has no policy on these tables: the rows change as
-- werbot_system. A relay session reads as tcp from here on.
SET LOCAL ROLE werbot_system;
DELETE FROM stream_ticket WHERE mode = 'relay';
UPDATE session SET transport = 'tcp' WHERE transport = 'relay';
SET LOCAL ROLE werbot_owner;
ALTER TABLE stream_ticket DROP CONSTRAINT stream_ticket_mode_check,
    ADD CONSTRAINT stream_ticket_mode_check CHECK (mode IN ('observe', 'web', 'exec', 'stream', 'moderate'));
ALTER TABLE session DROP CONSTRAINT session_transport_check,
    ADD CONSTRAINT session_transport_check CHECK (transport IN ('tcp', 'ws', 'internal')) NOT VALID;
ALTER TABLE session VALIDATE CONSTRAINT session_transport_check;
ALTER TABLE gateway DROP COLUMN relay;
