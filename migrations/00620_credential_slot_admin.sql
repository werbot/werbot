-- +goose Up
-- The admin slot holds the credential Enterprise modules use to manage a
-- resource (dynamic users, rotation); it alone carries a login name.
ALTER TABLE credential
    ADD COLUMN username text NOT NULL DEFAULT '',
    DROP CONSTRAINT credential_slot_check,
    ADD CONSTRAINT credential_slot_check CHECK (slot IN ('primary', 'agent_readonly', 'admin')),
    ADD CONSTRAINT credential_username_check CHECK ((slot = 'admin') = (username <> ''));

-- +goose Down
DELETE FROM credential WHERE slot = 'admin';
ALTER TABLE credential
    DROP CONSTRAINT credential_username_check,
    DROP CONSTRAINT credential_slot_check,
    ADD CONSTRAINT credential_slot_check CHECK (slot IN ('primary', 'agent_readonly')),
    DROP COLUMN username;
