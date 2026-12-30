-- name: ListUserOrganizations :many
-- The organizations where the membership of the user is enabled and not expired,
-- by name; with only_org_id that one alone. support: a temporary member.
SELECT o.id, o.name, o.state, o.parent_id, m.role, s.sso_enforced, (m.support_request_id IS NOT NULL)::bool AS support
FROM membership m
JOIN organization o ON o.id = m.org_id
JOIN org_setting s ON s.org_id = m.org_id
WHERE m.user_id = @user_id AND m.disabled_at IS NULL AND (m.expires_at IS NULL OR m.expires_at > now())
    AND (sqlc.narg(only_org_id)::uuid IS NULL OR m.org_id = sqlc.narg(only_org_id))
ORDER BY o.name, o.id;

-- name: UsersMayCreateOrgs :one
-- Whether users other than instance admins may create organizations.
SELECT (org_creation = 'users')::bool AS allowed FROM installation;

-- name: ReplaceSession :execrows
-- Ends the session old_id of org_id and gives the new one of token_hash the
-- time of its last second factor. 0 rows: the old session has ended already.
WITH old AS (DELETE FROM user_session o WHERE o.id = @old_id AND o.org_id = @org_id RETURNING o.mfa_at)
UPDATE user_session s SET mfa_at = old.mfa_at FROM old WHERE s.token_hash = @token_hash;

-- name: IsOrphaned :one
-- Whether the user has no membership left, a disabled one included, and is not
-- an instance admin. A temporary one keeps no account: it ends with it. Under
-- the lock of LockUserForDeletion no membership appears after the answer.
SELECT EXISTS (SELECT 1 FROM users u WHERE u.id = @id AND NOT u.instance_admin
    AND NOT EXISTS (SELECT 1 FROM membership m WHERE m.user_id = u.id AND m.support_request_id IS NULL));
