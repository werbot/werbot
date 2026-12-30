-- +goose Up
-- Instance admins run the installation (license, organizations); setup makes
-- the first user one. The enabled owners of the only organization become
-- instance admins; with several organizations nobody does, and the operator
-- sets the flag by SQL. org_creation: who may create an organization.
ALTER TABLE users ADD COLUMN instance_admin boolean NOT NULL DEFAULT false;
ALTER TABLE installation
    ADD COLUMN org_creation text NOT NULL DEFAULT 'admins' CHECK (org_creation IN ('admins', 'users'));

-- werbot_owner has no policy on users: the rows change as werbot_system.
SET LOCAL ROLE werbot_system;
UPDATE users SET instance_admin = true
WHERE (SELECT count(*) FROM organization) = 1
  AND id IN (SELECT user_id FROM membership WHERE role = 'owner' AND disabled_at IS NULL);
SET LOCAL ROLE werbot_owner;

-- werbot_app may update its user's own row (policy user_write), but never
-- instance_admin: it gets UPDATE on the other columns by name, and no INSERT
-- (users are created as werbot_system). A later column of users that
-- werbot_app writes needs its own GRANT UPDATE (<column>).
REVOKE INSERT, UPDATE ON users FROM werbot_app;
GRANT UPDATE (id, email, login, name, password_hash, created_at, updated_at, email_verified_at) ON users TO werbot_app;

-- +goose Down
-- The REVOKE takes the column grants; the table-level ones of 00760 return.
REVOKE UPDATE ON users FROM werbot_app;
GRANT INSERT, UPDATE ON users TO werbot_app;
ALTER TABLE installation DROP COLUMN org_creation;
ALTER TABLE users DROP COLUMN instance_admin;
