-- +goose Up
-- setup_at: when the installation was set up; NULL: never. The first setup of the web
-- UI is closed from then on, also when no account is left (internal/identity,
-- werbot-server setup). An installation with an account or an organization is set up.
ALTER TABLE installation ADD COLUMN setup_at timestamptz NULL;

-- werbot_owner has no policy on users and organization: they are read as werbot_system.
SET LOCAL ROLE werbot_system;
UPDATE installation SET setup_at = now()
WHERE EXISTS (SELECT 1 FROM users) OR EXISTS (SELECT 1 FROM organization);
SET LOCAL ROLE werbot_owner;

-- +goose Down
ALTER TABLE installation DROP COLUMN setup_at;
