-- name: ItemResources :many
-- Every resource of the organization with its labels as one object.
SELECT r.id, r.name,
    coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
              WHERE l.org_id = r.org_id AND l.resource_id = r.id), '{}')::jsonb AS labels
FROM resource r
WHERE r.org_id = @org_id
ORDER BY r.name, r.id;

-- name: ItemBindings :many
-- Every binding with the name of its subject (user login or team name).
SELECT b.id, b.subject_type, b.subject_id, b.resource_id, b.label_selector,
    coalesce(u.login, t.name, '')::text AS subject_name
FROM access_binding b
LEFT JOIN users u ON b.subject_type = 'user' AND u.id = b.subject_id
LEFT JOIN team t ON b.subject_type = 'team' AND t.id = b.subject_id AND t.org_id = b.org_id
WHERE b.org_id = @org_id;

-- name: ItemTeamMembers :many
SELECT tm.team_id, t.name AS team_name, tm.user_id, u.login
FROM team_member tm
JOIN team t ON t.id = tm.team_id AND t.org_id = tm.org_id
JOIN users u ON u.id = tm.user_id
WHERE tm.org_id = @org_id;

-- name: ItemGrants :many
-- The live grants.
SELECT g.id, g.user_id, u.login, g.resource_id, r.name AS resource_name, g.expires_at
FROM access_grant g
JOIN users u ON u.id = g.user_id
JOIN resource r ON r.id = g.resource_id AND r.org_id = g.org_id
WHERE g.org_id = @org_id AND g.revoked_at IS NULL AND g.expires_at > now();

-- name: ItemAgents :many
-- The active agents with their sponsors.
SELECT a.id, a.name, a.sponsor_user_id, u.login
FROM agent a
JOIN users u ON u.id = a.sponsor_user_id
WHERE a.org_id = @org_id AND a.status = 'active';

-- name: RevokeUserGrant :one
-- Ends the unrevoked grant id of the user now; no row: gone, revoked or
-- another user's.
UPDATE access_grant SET revoked_at = now()
WHERE id = @id AND org_id = @org_id AND user_id = @user_id AND revoked_at IS NULL
RETURNING resource_id;
