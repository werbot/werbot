-- +goose Up
-- The external login an mfa_login token finishes: the IdP kind and id
-- (NULL for a password login). Other token kinds leave both NULL.
ALTER TABLE one_time_token ADD COLUMN login_method text NULL, ADD COLUMN idp_id uuid NULL;

-- +goose Down
ALTER TABLE one_time_token DROP COLUMN login_method, DROP COLUMN idp_id;
