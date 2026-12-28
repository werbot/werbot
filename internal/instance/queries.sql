-- name: ListOrganizations :many
-- A page of the organizations, oldest first, or only the one with @id. A
-- member counts whether disabled or not, but not support. Active users are the
-- people with a usage_daily row on the last 30 UTC days, today included; the page is taken
-- first, so they are counted only for its rows.
SELECT o.id, o.name, o.state, o.created_at,
    (SELECT count(*) FROM membership m WHERE m.org_id = o.id AND m.support_request_id IS NULL) AS members,
    (SELECT count(DISTINCT u.subject_id) FROM usage_daily u
     WHERE u.org_id = o.id AND u.kind = 'human' AND u.day > sqlc.arg(today)::date - 30) AS active_30d
FROM (SELECT id, name, state, created_at FROM organization
      WHERE sqlc.narg('id')::uuid IS NULL OR id = sqlc.narg('id')
      ORDER BY created_at, id LIMIT @row_limit OFFSET @row_offset) o
ORDER BY o.created_at, o.id;

-- name: GetOrgCreation :one
SELECT org_creation FROM installation;

-- name: SetOrgCreation :one
UPDATE installation SET org_creation = @org_creation RETURNING org_creation;

-- name: ListInstanceAdmins :many
-- A page of the instance admins, the oldest account first.
SELECT id, name, login, email FROM users WHERE instance_admin
ORDER BY created_at, id LIMIT @row_limit OFFSET @row_offset;

-- name: HasEmail :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = @id AND lower(email) = lower(@email::text));

-- name: OwnedOrganizations :many
-- The organizations that the user owns, without those being deleted.
SELECT o.id FROM membership m JOIN organization o ON o.id = m.org_id
WHERE m.user_id = @user_id AND m.role = 'owner' AND m.disabled_at IS NULL AND o.state <> 'pending_deletion';

-- name: LockUser :exec
SELECT id FROM users WHERE id = @id FOR NO KEY UPDATE;
