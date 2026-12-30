-- +goose Up
-- idp_bound: the session was opened through the identity provider of its
-- organization, which has not verified the domain of the user's email, while
-- the installation had another organization. It acts in its organization only:
-- no instance admin rights, no change of an account another organization
-- shares. Open sessions and pending sign-ins are not bound; a writer that
-- forgets the column gets a bound row.
ALTER TABLE user_session ADD COLUMN idp_bound boolean NOT NULL DEFAULT false;
ALTER TABLE user_session ALTER COLUMN idp_bound SET DEFAULT true;
ALTER TABLE cli_session ADD COLUMN idp_bound boolean NOT NULL DEFAULT false;
ALTER TABLE cli_session ALTER COLUMN idp_bound SET DEFAULT true;
-- The CLI sign-ins carry the value of the session that approves them.
ALTER TABLE oauth_auth_request ADD COLUMN idp_bound boolean NOT NULL DEFAULT false;
ALTER TABLE oauth_auth_request ALTER COLUMN idp_bound SET DEFAULT true;
ALTER TABLE oauth_device_code ADD COLUMN idp_bound boolean NOT NULL DEFAULT false;
ALTER TABLE oauth_device_code ALTER COLUMN idp_bound SET DEFAULT true;

-- The organization of the bound session that added the key: the key signs in
-- there only. NULL, also for every existing key: in each organization of the
-- user. NULL is the open value, so every insert names the column.
ALTER TABLE user_ssh_key ADD COLUMN bound_org_id uuid NULL REFERENCES organization(id) ON DELETE CASCADE;

-- +goose Down
-- Without the columns a bound row is a free one, also after the next up: the
-- rows go, as werbot_system (werbot_owner has no policy on these tables, its
-- DELETE finds no row). Agent profiles stay: they are bound only by the
-- default and never act as their sponsor.
SET LOCAL ROLE werbot_system;
DELETE FROM user_ssh_key WHERE bound_org_id IS NOT NULL;
DELETE FROM user_session WHERE idp_bound;
DELETE FROM cli_session WHERE idp_bound AND (agent_id IS NULL OR client_id <> 'werbot-cli');
DELETE FROM oauth_auth_request WHERE idp_bound;
DELETE FROM oauth_device_code WHERE idp_bound;
SET LOCAL ROLE werbot_owner;
ALTER TABLE user_ssh_key DROP COLUMN bound_org_id;
ALTER TABLE oauth_device_code DROP COLUMN idp_bound;
ALTER TABLE oauth_auth_request DROP COLUMN idp_bound;
ALTER TABLE cli_session DROP COLUMN idp_bound;
ALTER TABLE user_session DROP COLUMN idp_bound;
