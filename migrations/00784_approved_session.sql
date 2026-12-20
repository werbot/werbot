-- +goose Up
-- The browser session that approved a CLI sign-in: the code goes with it, so
-- whatever ends the session ends the code. werbot_app, which revokes sessions,
-- has no policy on these tables; a referential action needs none. NULL: not
-- approved yet, or approved before this migration (a code lives 10 minutes).
ALTER TABLE oauth_auth_request ADD COLUMN approved_session uuid NULL REFERENCES user_session(id) ON DELETE CASCADE;
CREATE INDEX oauth_auth_request_approved_session_idx ON oauth_auth_request (approved_session);
ALTER TABLE oauth_device_code ADD COLUMN approved_session uuid NULL REFERENCES user_session(id) ON DELETE CASCADE;
CREATE INDEX oauth_device_code_approved_session_idx ON oauth_device_code (approved_session);

-- +goose Down
ALTER TABLE oauth_device_code DROP COLUMN approved_session;
ALTER TABLE oauth_auth_request DROP COLUMN approved_session;
