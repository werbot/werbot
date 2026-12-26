-- name: FindMemberByEmail :one
-- GetMemberByEmail without the lock: whose sign-in it is, before it begins.
SELECT u.id FROM users u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND m.support_request_id IS NULL AND lower(u.email) = @email;

-- name: GetMemberByEmail :one
-- The user stays locked as by LockUser, so the email cannot move away after the
-- match; one whose email changed meanwhile is no row, nor is a temporary member: the
-- identity provider of the organization does not speak for that account.
SELECT u.id FROM users u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND m.support_request_id IS NULL AND lower(u.email) = @email FOR NO KEY UPDATE OF u;

-- name: LoginTaken :one
SELECT EXISTS (SELECT 1 FROM users WHERE login = @login);

-- name: SetExternalRole :one
-- An IdP mapping never changes an owner nor a temporary member; the old role, or no row
-- when nothing changed.
UPDATE membership m SET role = @role
FROM membership old
WHERE m.org_id = @org_id AND m.user_id = @user_id AND m.role NOT IN ('owner', @role) AND m.support_request_id IS NULL
    AND old.org_id = m.org_id AND old.user_id = m.user_id
RETURNING old.role;

-- name: SetExternalRoles :many
-- SetExternalRole for each of users, by user_id: those whose role it changed, with the old one.
WITH old AS MATERIALIZED (
    SELECT user_id, role FROM membership WHERE org_id = @org_id AND user_id = ANY(@users::uuid[])
        AND role NOT IN ('owner', @role) AND support_request_id IS NULL
    ORDER BY user_id FOR NO KEY UPDATE
)
UPDATE membership m SET role = @role FROM old WHERE m.org_id = @org_id AND m.user_id = old.user_id
RETURNING m.user_id, old.role;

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

-- name: DeleteOrgUserSessions :execrows
DELETE FROM user_session WHERE org_id = @org_id AND user_id = @user_id;

-- name: RevokeOrgUserCLISessions :many
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE org_id = @org_id AND user_id = @user_id AND revoked_at IS NULL
RETURNING id;
