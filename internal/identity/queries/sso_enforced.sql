-- name: ListOrgIdPs :many
-- The enabled OIDC IdPs of the organization.
SELECT id, name FROM idp_oidc WHERE org_id = @org_id AND enabled;

-- name: LockSSOEnforced :one
-- FOR SHARE: a change of the setting waits for a transaction that opens a
-- session, or that transaction waits and reads the new value.
SELECT sso_enforced FROM org_setting WHERE org_id = @org_id FOR SHARE;

-- name: SetSSOEnforced :exec
UPDATE org_setting SET sso_enforced = @sso_enforced, updated_at = now() WHERE org_id = @org_id;

-- name: DeleteNonOwnerSessions :exec
-- The cookie sessions in the organization of every member but the owners; keep_id stays.
DELETE FROM user_session s USING membership m
WHERE s.org_id = @org_id AND m.org_id = s.org_id AND m.user_id = s.user_id AND m.role <> 'owner' AND s.id <> @keep_id;
