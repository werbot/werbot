-- name: GetMemberByEmail :one
SELECT u.id FROM users u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND lower(u.email) = @email;

-- name: LoginTaken :one
SELECT EXISTS (SELECT 1 FROM users WHERE login = @login);

-- name: SetExternalRole :one
-- An IdP mapping never changes an owner; the old role, or no row when nothing changed.
UPDATE membership m SET role = @role
FROM membership old
WHERE m.org_id = @org_id AND m.user_id = @user_id AND m.role NOT IN ('owner', @role)
    AND old.org_id = m.org_id AND old.user_id = m.user_id
RETURNING old.role;

-- name: AddExternalTeams :many
-- Teams deleted since the mapping was written are skipped; the teams joined.
INSERT INTO team_member (team_id, org_id, user_id)
SELECT t.id, t.org_id, @user_id FROM team t
WHERE t.org_id = @org_id AND t.id = ANY(@team_ids::uuid[])
ON CONFLICT DO NOTHING
RETURNING team_id;

-- name: RemoveExternalTeams :many
-- The teams left.
DELETE FROM team_member WHERE org_id = @org_id AND user_id = @user_id AND team_id = ANY(@team_ids::uuid[])
RETURNING team_id;

-- name: ListEnabledIdPs :many
-- Every enabled IdP of the installation (Community has one organization).
SELECT id, name FROM idp_oidc WHERE enabled ORDER BY name, id;

-- name: DeleteOrgUserSessions :execrows
DELETE FROM user_session WHERE org_id = @org_id AND user_id = @user_id;

-- name: RevokeOrgUserCLISessions :many
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE org_id = @org_id AND user_id = @user_id AND revoked_at IS NULL
RETURNING id;
