-- +goose Up
-- When the member's sessions were last revoked (SSF/CAEP session-revoked,
-- deprovision): a session whose user was authenticated at or before it starts
-- no more, so one in flight at the revoke (authenticated, not yet recorded)
-- does not survive it. NULL: never revoked.
ALTER TABLE membership ADD COLUMN sessions_revoked_at timestamptz NULL;

-- +goose Down
ALTER TABLE membership DROP COLUMN sessions_revoked_at;
