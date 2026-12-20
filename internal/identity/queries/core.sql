-- name: LockSetup :exec
SELECT pg_advisory_xact_lock(@key::bigint);

-- name: HasUsers :one
SELECT EXISTS (SELECT 1 FROM users);

-- name: CreateOrganization :one
INSERT INTO organization (name) VALUES (@name) RETURNING id;

-- name: CreateUser :one
INSERT INTO users (email, login, name, password_hash)
VALUES (@email, @login, @name, @password_hash)
RETURNING id;

-- name: CreateInstanceAdmin :one
-- The first user, made by Setup: the only query that writes instance_admin.
INSERT INTO users (email, login, name, password_hash, instance_admin)
VALUES (@email, @login, @name, @password_hash, true)
RETURNING id;

-- name: CreateMembership :exec
INSERT INTO membership (org_id, user_id, role) VALUES (@org_id, @user_id, @role);

-- name: GetLoginUser :one
-- The user's first enabled membership (by created_at) a password may open a
-- session in is the organization of the session: with sso_enforced only an
-- owner's counts. disabled is set when every such membership is disabled. A
-- user without one is still found.
SELECT u.id, u.password_hash, m.org_id, (m.disabled_at IS NOT NULL)::bool AS disabled
FROM users u LEFT JOIN membership m ON m.user_id = u.id AND (m.role = 'owner'
    OR NOT EXISTS (SELECT 1 FROM org_setting s WHERE s.org_id = m.org_id AND s.sso_enforced))
WHERE lower(u.email) = @email
ORDER BY (m.disabled_at IS NOT NULL), m.created_at
LIMIT 1;

-- name: CreateSession :execrows
-- No row is inserted unless the membership exists and is enabled.
-- idp_domain: the domain of the user's email when an identity provider of the
-- organization opens the session, else NULL. idp_bound (migration 00783): such
-- a session while there is another organization, unless this one verified the
-- domain. Runs as werbot_system: werbot_app sees no other organization.
INSERT INTO user_session (token_hash, user_id, org_id, expires_at, ip, user_agent, idp_bound)
SELECT @token_hash, m.user_id, m.org_id, now() + interval '7 days', @ip, @user_agent,
    sqlc.narg(idp_domain)::text IS NOT NULL AND EXISTS (SELECT 1 FROM organization o WHERE o.id <> m.org_id)
    AND NOT EXISTS (SELECT 1 FROM org_domain d WHERE d.org_id = m.org_id AND d.domain = sqlc.narg(idp_domain) AND d.verified_at IS NOT NULL)
FROM membership m WHERE m.org_id = @org_id AND m.user_id = @user_id AND m.disabled_at IS NULL;

-- name: ExtendSession :exec
UPDATE user_session SET last_seen_at = now(), expires_at = now() + interval '7 days'
WHERE id = @id AND org_id = @org_id;

-- name: DeleteSession :exec
DELETE FROM user_session WHERE id = @id AND org_id = @org_id;

-- name: GetSessionInfo :one
SELECT u.id, u.email, u.login, u.name, u.created_at, o.name AS org_name, m.role
FROM membership m
JOIN users u ON u.id = m.user_id
JOIN organization o ON o.id = m.org_id
WHERE m.org_id = @org_id AND m.user_id = @user_id;

-- name: GetInviteNames :one
-- The names of an owner invitation: the inviter is no member of the organization.
SELECT o.name AS org_name, u.name AS inviter FROM organization o, users u WHERE o.id = @org_id AND u.id = @user_id;

-- name: GetResetUser :one
-- The reset audit goes to the user's first organization, if any; a user without a password gets no reset.
SELECT u.id, u.name, m.org_id
FROM users u LEFT JOIN membership m ON m.user_id = u.id
WHERE lower(u.email) = @email AND u.password_hash <> ''
ORDER BY m.created_at
LIMIT 1;

-- name: UpdateUserPassword :exec
UPDATE users SET password_hash = @password_hash, updated_at = now() WHERE id = @id;

-- name: GetUserOrg :one
SELECT org_id FROM membership WHERE user_id = @user_id ORDER BY created_at LIMIT 1;

-- name: DeleteUserSessions :exec
DELETE FROM user_session WHERE user_id = @user_id;

-- name: GetProfile :one
SELECT id, email, login, name, created_at FROM users WHERE id = @id;

-- name: GetCertSubject :one
-- The login a user certificate names and whether an active lock holds its CLI session.
SELECT u.login, EXISTS (SELECT 1 FROM lock l WHERE l.org_id = @org_id AND l.target_type = 'cli_session'
    AND l.target_id = @cli_session_id::uuid AND (l.expires_at IS NULL OR l.expires_at > now()))::bool AS locked
FROM users u WHERE u.id = @user_id;

-- name: UpdateProfile :exec
-- A NULL email keeps the current one; a new email is not verified.
UPDATE users SET name = @name, email = coalesce(sqlc.narg(email), email), updated_at = now(),
    email_verified_at = CASE WHEN coalesce(sqlc.narg(email), email) = email THEN email_verified_at END
WHERE id = @id;

-- name: GetPasswordHash :one
SELECT password_hash FROM users WHERE id = @id;

-- name: DeleteOtherUserSessions :exec
DELETE FROM user_session WHERE user_id = @user_id AND id <> @keep_id;

-- name: LockOrgOwners :many
-- The enabled owners: a disabled owner never counts as the remaining one.
-- Fixed lock order (user_id) keeps concurrent owner changes deadlock-free.
SELECT user_id FROM membership WHERE org_id = @org_id AND role = 'owner' AND disabled_at IS NULL ORDER BY user_id FOR UPDATE;

-- name: LockInstanceAdmins :many
-- Every instance admin when user_id is one, else no row and no lock. One who
-- cannot sign in (no enabled membership) does not count as the remaining one.
-- NO KEY: rows that refer to the other admins are still inserted meanwhile.
SELECT u.id, EXISTS (SELECT 1 FROM membership m WHERE m.user_id = u.id AND m.disabled_at IS NULL)::bool AS can_sign_in
FROM users u
WHERE u.instance_admin AND EXISTS (SELECT 1 FROM users c WHERE c.id = @user_id AND c.instance_admin)
ORDER BY u.id FOR NO KEY UPDATE OF u;

-- name: DeleteUser :exec
DELETE FROM users WHERE id = @id;

-- name: ListSSHKeys :many
-- With only_org_id no key bound to another organization.
SELECT id, name, public_key, fingerprint_sha256, created_at, bound_org_id FROM user_ssh_key
WHERE user_id = @user_id AND (sqlc.narg(only_org_id)::uuid IS NULL OR bound_org_id IS NULL OR bound_org_id = sqlc.narg(only_org_id))
ORDER BY created_at, id;

-- name: CreateSSHKey :one
-- bound_org_id: the only organization the key signs in to, NULL for every
-- organization of the user.
INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256, bound_org_id)
VALUES (@user_id, @name, @public_key, @fingerprint_sha256, sqlc.narg(bound_org_id)::uuid)
RETURNING id, name, public_key, fingerprint_sha256, created_at, bound_org_id;

-- name: UpdateSSHKey :one
UPDATE user_ssh_key SET name = @name WHERE id = @id AND user_id = @user_id
RETURNING id, name, public_key, fingerprint_sha256, created_at, bound_org_id;

-- name: DeleteSSHKey :one
DELETE FROM user_ssh_key WHERE id = @id AND user_id = @user_id RETURNING fingerprint_sha256;

-- name: LookupSSHKeyUser :one
-- A key bound to another organization (bound_org_id) is no key here.
-- team_ids is NULL when the member is in no team, as UserTeams returns no rows.
-- The team sub-select runs with werbot.user_id unset (uuid.Nil: the tunnel's ReadInOrg has no user); team_member is filtered by werbot.org_id only.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM user_ssh_key k
JOIN users u ON u.id = k.user_id
JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE k.fingerprint_sha256 = @fingerprint_sha256 AND (k.bound_org_id IS NULL OR k.bound_org_id = m.org_id);

-- name: LookupLoginUser :one
-- Team sub-select as LookupSSHKeyUser (RLS note there).
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM users u
JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE u.login = @login;

-- name: ListMembers :many
SELECT u.id, u.email, u.login, u.name, u.created_at, m.role, m.created_at AS joined_at,
       m.disabled_at, coalesce(m.disabled_reason, '')::text AS disabled_reason
FROM membership m JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id
ORDER BY m.created_at, u.id;

-- name: IsMemberEmail :one
SELECT EXISTS (
    SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id
    WHERE m.org_id = @org_id AND lower(u.email) = @email
);

-- name: LockMemberRole :one
-- Callers lock the org's owners first (LockOrgOwners): one lock order for all role changes.
SELECT role, (disabled_at IS NOT NULL)::bool AS disabled FROM membership
WHERE org_id = @org_id AND user_id = @user_id FOR UPDATE;

-- name: UpdateMemberRole :exec
UPDATE membership SET role = @role WHERE org_id = @org_id AND user_id = @user_id;

-- name: DeleteMembership :exec
DELETE FROM membership WHERE org_id = @org_id AND user_id = @user_id;

-- name: LockMemberAgents :exec
-- The agents the member sponsors, FOR UPDATE before DeleteMembership cascades
-- to them: the cascade deletes cli_session before agent, while a freeze and a
-- run start lock agent before cli_session.
SELECT id FROM agent WHERE org_id = @org_id AND sponsor_user_id = @user_id ORDER BY id FOR UPDATE;

-- name: LockUserMemberships :many
-- The user's memberships in every organization, FOR UPDATE before
-- LockUserAgents: membership before agent, as RemoveMember locks them.
SELECT org_id FROM membership WHERE user_id = @user_id ORDER BY org_id FOR UPDATE;

-- name: LockUserAgents :exec
-- LockMemberAgents for every organization, before DeleteUser.
SELECT id FROM agent WHERE sponsor_user_id = @user_id ORDER BY org_id, id FOR UPDATE;

-- name: LockUserOwnedOrgs :many
-- Enabled owners of every organization the user owns, locked in (org_id, user_id) order.
SELECT m.org_id, m.user_id FROM membership m
WHERE m.role = 'owner' AND m.disabled_at IS NULL AND m.org_id IN (SELECT o.org_id FROM membership o WHERE o.user_id = @user_id AND o.role = 'owner')
ORDER BY m.org_id, m.user_id FOR UPDATE OF m;

-- name: ListTeams :many
SELECT t.id, t.name, t.created_at,
    COALESCE(array_agg(tm.user_id ORDER BY tm.user_id) FILTER (WHERE tm.user_id IS NOT NULL), '{}')::uuid[] AS member_user_ids
FROM team t LEFT JOIN team_member tm ON tm.team_id = t.id
WHERE t.org_id = @org_id
GROUP BY t.id
ORDER BY t.created_at, t.id;

-- name: TeamMemberIDs :many
SELECT user_id FROM team_member WHERE team_id = @team_id AND org_id = @org_id ORDER BY user_id;

-- name: CreateTeam :one
INSERT INTO team (org_id, name) VALUES (@org_id, @name) RETURNING id, created_at;

-- name: RenameTeam :one
UPDATE team SET name = @name WHERE id = @id AND org_id = @org_id RETURNING id, name, created_at;

-- name: DeleteTeam :one
DELETE FROM team WHERE id = @id AND org_id = @org_id RETURNING name;

-- name: RemoveTeamMember :execrows
DELETE FROM team_member WHERE team_id = @team_id AND org_id = @org_id AND user_id = @user_id;

-- name: UserTeams :many
SELECT team_id FROM team_member WHERE org_id = @org_id AND user_id = @user_id ORDER BY team_id;

-- name: ListOrgMembers :many
-- uuid order equals the order of the lowercase text form.
SELECT m.user_id,
       coalesce(array_agg(tm.team_id ORDER BY tm.team_id) FILTER (WHERE tm.team_id IS NOT NULL), '{}')::uuid[] AS team_ids
FROM membership m
LEFT JOIN team_member tm ON tm.org_id = m.org_id AND tm.user_id = m.user_id
WHERE m.org_id = @org_id
GROUP BY m.user_id
ORDER BY m.user_id;

-- name: CreateOrgSetting :exec
INSERT INTO org_setting (org_id) VALUES (@org_id);

-- name: GetOrgSettings :one
SELECT extract(epoch FROM cli_session_ttl)::bigint AS cli_session_ttl_secs,
       extract(epoch FROM cli_session_max)::bigint AS cli_session_max_secs,
       extract(epoch FROM grant_default_ttl)::bigint AS grant_default_ttl_secs,
       extract(epoch FROM grant_max_ttl)::bigint AS grant_max_ttl_secs,
       extract(epoch FROM request_pending_ttl)::bigint AS request_pending_ttl_secs,
       extract(epoch FROM command_approval_ttl)::bigint AS command_approval_ttl_secs,
       lock_mode, mask_output, require_mfa, mcp_allowed_client_domains,
       coalesce(trunc(extract(epoch FROM recording_retention)), 0)::bigint AS recording_retention_secs,
       llm_base_url, llm_model, (llm_api_key_ciphertext IS NOT NULL)::bool AS llm_key_set, sso_enforced
FROM org_setting WHERE org_id = @org_id;

-- name: LockOrgSettings :one
SELECT extract(epoch FROM cli_session_ttl)::bigint AS cli_session_ttl_secs,
       extract(epoch FROM cli_session_max)::bigint AS cli_session_max_secs,
       extract(epoch FROM grant_default_ttl)::bigint AS grant_default_ttl_secs,
       extract(epoch FROM grant_max_ttl)::bigint AS grant_max_ttl_secs,
       extract(epoch FROM request_pending_ttl)::bigint AS request_pending_ttl_secs,
       extract(epoch FROM command_approval_ttl)::bigint AS command_approval_ttl_secs,
       lock_mode, mask_output, require_mfa, mcp_allowed_client_domains,
       coalesce(trunc(extract(epoch FROM recording_retention)), 0)::bigint AS recording_retention_secs,
       llm_base_url, llm_model, (llm_api_key_ciphertext IS NOT NULL)::bool AS llm_key_set, sso_enforced
FROM org_setting WHERE org_id = @org_id FOR UPDATE;

-- name: UpdateOrgSettings :exec
UPDATE org_setting SET
    cli_session_ttl = make_interval(secs => @cli_session_ttl_secs::float8),
    cli_session_max = make_interval(secs => @cli_session_max_secs::float8),
    grant_default_ttl = make_interval(secs => @grant_default_ttl_secs::float8),
    grant_max_ttl = make_interval(secs => @grant_max_ttl_secs::float8),
    request_pending_ttl = make_interval(secs => @request_pending_ttl_secs::float8),
    command_approval_ttl = make_interval(secs => @command_approval_ttl_secs::float8),
    lock_mode = @lock_mode,
    mask_output = @mask_output,
    require_mfa = @require_mfa,
    mcp_allowed_client_domains = coalesce(@mcp_allowed_client_domains::text[], '{}'),
    recording_retention = make_interval(secs => nullif(@recording_retention_secs::float8, 0)),
    llm_base_url = @llm_base_url,
    llm_model = @llm_model,
    updated_at = now()
WHERE org_id = @org_id;

-- name: SetOrgLLMKey :exec
UPDATE org_setting SET llm_api_key_ciphertext = sqlc.narg(ciphertext), llm_key_id = sqlc.narg(key_id), updated_at = now()
WHERE org_id = @org_id;

-- name: GetOrgLLM :one
SELECT llm_base_url, llm_model, llm_api_key_ciphertext, llm_key_id FROM org_setting WHERE org_id = @org_id;

-- name: GetMemberRole :one
SELECT role, (disabled_at IS NOT NULL)::bool AS disabled FROM membership WHERE org_id = @org_id AND user_id = @user_id;

-- name: IsSharedAccount :one
-- Whether the account is not org_id's alone: the user is a member, also a
-- disabled one, of another organization, or an instance admin. Only
-- werbot_system sees the other organizations.
SELECT (EXISTS (SELECT 1 FROM membership WHERE user_id = @user_id AND org_id <> @org_id)
    OR EXISTS (SELECT 1 FROM users WHERE id = @user_id AND instance_admin))::bool AS shared;

-- name: LockLoginMember :one
-- The user FOR KEY SHARE, then the membership FOR SHARE (lock order:
-- ensureDeletable): a change of the role, the removal and the deletion of the
-- account wait for the session, parallel logins of the user do not.
WITH u AS MATERIALIZED (SELECT id FROM users WHERE id = @user_id FOR KEY SHARE)
SELECT m.role, (m.disabled_at IS NOT NULL)::bool AS disabled
FROM u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id FOR SHARE OF m;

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

-- name: LookupCertUser :one
-- An SSH certificate: its live cli_session, the member, the principal login. Team sub-select as LookupLoginUser.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM cli_session c
JOIN membership m ON m.org_id = c.org_id AND m.user_id = c.user_id
JOIN users u ON u.id = c.user_id
WHERE c.id = @id AND c.org_id = @org_id AND c.user_id = @user_id AND u.login = @login
  AND c.revoked_at IS NULL AND c.expires_at > now() AND c.absolute_expires_at > now();
