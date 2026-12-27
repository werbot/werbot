-- name: InstallationID :one
SELECT id FROM installation;

-- name: LockInstallation :one
-- Serializes license changes and returns the installation id.
SELECT id FROM installation FOR UPDATE;

-- name: InstallationMarks :one
-- The recorded marks, the JSON null for none, and those of this database. set_up: somebody
-- has set up the installation, or it has data that something else than Setup has created.
SELECT coalesce(i.bound_to, 'null')::jsonb AS bound_to, coalesce(i.stopped, 'null')::jsonb AS stopped, 'installation'::regclass::oid::bigint AS table_oid,
       (SELECT d.oid FROM pg_catalog.pg_database d WHERE d.datname = current_database())::bigint AS database_oid,
       (i.setup_at IS NOT NULL OR EXISTS (SELECT 1 FROM users) OR EXISTS (SELECT 1 FROM organization))::bool AS set_up
FROM installation i;

-- name: SetInstallationMarks :exec
UPDATE installation SET bound_to = @bound_to::jsonb, stopped = nullif(@stopped::jsonb, 'null');

-- name: ClusterNumber :one
SELECT system_identifier::text FROM pg_control_system();

-- name: OrganizationsToDelete :many
SELECT name, purge_after::timestamptz AS due FROM organization WHERE state = 'pending_deletion' AND purge_after IS NOT NULL ORDER BY purge_after, id;

-- name: GatewaysLeft :one
-- For the gateways outside the servers, so without the pool "local", of one organization or
-- of all: when the first certificate that is still valid ends (the epoch: there is none), and
-- how many have ended since.
SELECT coalesce(min(i.cert_expires_at) FILTER (WHERE i.cert_expires_at > now()), 'epoch')::timestamptz AS until,
       count(*) FILTER (WHERE i.cert_expires_at > @since AND i.cert_expires_at <= now()) AS expired,
       count(*) AS total
FROM gateway_instance i
JOIN gateway g ON g.id = i.gateway_id
WHERE g.name <> 'local' AND (sqlc.narg(org_id)::uuid IS NULL OR g.org_id = sqlc.narg(org_id)::uuid);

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
-- license does not go unnoticed, the enabled owners of every organization. A
-- temporary membership of support does not count.
SELECT DISTINCT u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.disabled_at IS NULL AND m.support_request_id IS NULL AND (u.instance_admin OR m.role = 'owner' AND NOT EXISTS (
    SELECT 1 FROM membership am JOIN users a ON a.id = am.user_id WHERE a.instance_admin AND am.disabled_at IS NULL
        AND am.support_request_id IS NULL))
ORDER BY u.email;

-- name: UpdateInstallationUsage :one
-- Counts the people and agents with a usage_daily row on the last 30 UTC days,
-- today included, each once across organizations. An installation with an account is
-- set up, whoever made the account.
UPDATE installation SET
    active_users = (SELECT count(DISTINCT u.subject_id) FROM usage_daily u WHERE u.kind = 'human' AND u.day > sqlc.arg(today)::date - 30),
    active_agents = (SELECT count(DISTINCT u.subject_id) FROM usage_daily u WHERE u.kind = 'agent' AND u.day > sqlc.arg(today)::date - 30),
    usage_at = @usage_at::timestamptz,
    setup_at = coalesce(setup_at, CASE WHEN EXISTS (SELECT 1 FROM users) THEN now() END)
RETURNING active_users, active_agents;
