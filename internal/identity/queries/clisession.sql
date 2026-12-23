-- name: ListCLISessions :many
-- Agent profiles are listed with their agent; MCP client sessions here.
SELECT id, user_id, client_id, hostname, ip, created_at, last_used_at, expires_at, absolute_expires_at
FROM cli_session
WHERE org_id = @org_id AND user_id = @user_id AND revoked_at IS NULL AND (agent_id IS NULL OR client_id <> 'werbot-cli')
  AND expires_at > now() AND absolute_expires_at > now()
ORDER BY created_at DESC;

-- name: RevokeCLISession :execrows
-- A manager revokes any session of the organization, others only their own.
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE id = @id AND org_id = @org_id AND revoked_at IS NULL AND (@manager::bool OR user_id = @user_id);

-- name: RevokeUserCLISessions :many
-- A new password or email ends the user's CLI sessions in every organization but keep_id.
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE user_id = @user_id AND id <> @keep_id AND revoked_at IS NULL
RETURNING id;

-- name: DeleteOrgSessions :exec
-- With them go the CLI codes they approved (approved_session).
DELETE FROM user_session WHERE org_id = @org_id;

-- name: RevokeOrgCLISessions :many
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE org_id = @org_id AND revoked_at IS NULL
RETURNING id;

-- name: LookupCertUser :one
-- An SSH certificate: its live cli_session, the member (not an expired one), the
-- principal login. Team sub-select as LookupLoginUser.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM cli_session c
JOIN membership m ON m.org_id = c.org_id AND m.user_id = c.user_id
JOIN users u ON u.id = c.user_id
WHERE c.id = @id AND c.org_id = @org_id AND c.user_id = @user_id AND u.login = @login
  AND (m.expires_at IS NULL OR m.expires_at > now())
  AND c.revoked_at IS NULL AND c.expires_at > now() AND c.absolute_expires_at > now();

-- name: DeleteApprovedAuthRequests :exec
-- The CLI sign-ins user_id approved that wait for their exchange. Those of an
-- ended session are gone with it (approved_session). Deleted, not expired: an
-- exchange that waits for this transaction began before its now(). The loopback
-- codes go before the device codes (DeleteApprovedDeviceCodes), in the order of
-- the cascade from user_session.
DELETE FROM oauth_auth_request WHERE user_id = @user_id::uuid;

-- name: DeleteApprovedDeviceCodes :exec
DELETE FROM oauth_device_code WHERE user_id = @user_id::uuid AND status = 'approved';
