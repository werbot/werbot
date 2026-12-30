-- +goose Up
-- email_change is the link that sets a new email of its user: the email column
-- holds the new address, which takes effect only when the link is followed.
ALTER TABLE one_time_token DROP CONSTRAINT one_time_token_kind_check,
    ADD CONSTRAINT one_time_token_kind_check CHECK (kind IN ('invite', 'password_reset', 'account_deletion', 'mfa_login', 'email_change'));

-- +goose Down
SET LOCAL ROLE werbot_system;
DELETE FROM one_time_token WHERE kind = 'email_change';
SET LOCAL ROLE werbot_owner;
ALTER TABLE one_time_token DROP CONSTRAINT one_time_token_kind_check,
    ADD CONSTRAINT one_time_token_kind_check CHECK (kind IN ('invite', 'password_reset', 'account_deletion', 'mfa_login'));
