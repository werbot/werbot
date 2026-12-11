-- +goose Up
-- When the user last proved the mailbox of users.email: an accepted invite, a
-- password reset or a login whose identity provider vouched for the email.
-- No backfill: only a new proof verifies. Changing the email clears it.
ALTER TABLE users ADD COLUMN email_verified_at timestamptz NULL;

-- +goose Down
ALTER TABLE users DROP COLUMN email_verified_at;
