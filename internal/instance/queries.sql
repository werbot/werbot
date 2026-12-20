-- name: ListOrganizations :many
-- A page of the organizations, oldest first, or only the one with @id. A
-- member counts whether disabled or not. Active users are the people with an
-- audit event in the organization; the page is taken first, so they are
-- counted only for its rows.
SELECT o.id, o.name, o.created_at,
    (SELECT count(*) FROM membership m WHERE m.org_id = o.id) AS members,
    (SELECT count(DISTINCT a.actor_user_id) FROM audit_event a
     WHERE a.org_id = o.id AND a.actor_kind = 'user' AND a.created_at >= now() - interval '30 days') AS active_30d
FROM (SELECT id, name, created_at FROM organization
      WHERE sqlc.narg('id')::uuid IS NULL OR id = sqlc.narg('id')
      ORDER BY created_at, id LIMIT @row_limit OFFSET @row_offset) o
ORDER BY o.created_at, o.id;

-- name: GetOrgCreation :one
SELECT org_creation FROM installation;

-- name: SetOrgCreation :one
UPDATE installation SET org_creation = @org_creation RETURNING org_creation;
