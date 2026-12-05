-- name: InstallationID :one
SELECT id FROM installation;

-- name: LockInstallation :one
-- Serializes license changes and returns the installation id.
SELECT id FROM installation FOR UPDATE;

-- name: InstallationUsage :one
SELECT active_users, active_agents, usage_at FROM installation;

-- name: GetLicense :one
SELECT payload, signature, state FROM license;

-- name: DeleteLicense :many
DELETE FROM license RETURNING id;

-- name: InsertLicense :exec
INSERT INTO license (id, payload, signature, kid, state, uploaded_by)
VALUES (@id, @payload, @signature, @kid, @state, @uploaded_by);

-- name: NotifyLicenseChanged :exec
SELECT pg_notify('werbot_license_changed', '');
