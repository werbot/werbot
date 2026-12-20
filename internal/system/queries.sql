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

-- name: LockLicense :one
-- Serializes the license jobs with each other and with license changes.
SELECT id, payload, signature, state, notified_at, over_limit_notified_at FROM license FOR UPDATE;

-- name: SetLicenseState :exec
UPDATE license SET state = @state;

-- name: MarkLicenseNotified :exec
UPDATE license SET notified_at = @at::timestamptz;

-- name: MarkLicenseOverLimitNotified :exec
UPDATE license SET over_limit_notified_at = @at::timestamptz;

-- name: OrganizationIDs :many
SELECT id FROM organization ORDER BY id;

-- name: LicenseMailEmails :many
-- Instance admins with an enabled membership; without any, so that an expiring
-- license does not go unnoticed, the enabled owners of every organization.
SELECT DISTINCT u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.disabled_at IS NULL AND (u.instance_admin OR m.role = 'owner' AND NOT EXISTS (
    SELECT 1 FROM membership am JOIN users a ON a.id = am.user_id WHERE a.instance_admin AND am.disabled_at IS NULL))
ORDER BY u.email;

-- name: UpdateInstallationUsage :one
-- Counts people who signed in or opened a session and agents that started a
-- run since @since. The created_at predicate prunes audit_event partitions.
UPDATE installation SET
    active_users = (SELECT count(DISTINCT a.actor_user_id) FROM audit_event a
                    WHERE a.action IN ('auth.login', 'session.start') AND a.created_at >= @since),
    active_agents = (SELECT count(DISTINCT r.agent_id) FROM agent_run r WHERE r.started_at >= @since),
    usage_at = @usage_at::timestamptz
RETURNING active_users, active_agents;
