-- name: CreateOrganization :one
INSERT INTO organization (name) VALUES (@name) RETURNING id;

-- name: CreateUser :one
INSERT INTO users (email, login, name, password_hash)
VALUES (@email, @login, @name, @password_hash)
RETURNING id;

-- name: CreateInstanceAdmin :one
-- The first user, made by Setup: the only query that gives the right of an
-- instance admin.
INSERT INTO users (email, login, name, password_hash, instance_admin)
VALUES (@email, @login, @name, @password_hash, true)
RETURNING id;

-- name: CreateMembership :exec
INSERT INTO membership (org_id, user_id, role) VALUES (@org_id, @user_id, @role);

-- name: OrgActive :one
-- Read without a lock: a sign-in does not wait for a change of the state.
SELECT (state = 'active')::bool FROM organization WHERE id = @id;

-- name: GetLoginUser :one
-- The user's first enabled membership (in an active organization, then by
-- created_at) a password may open a session in is the organization of the
-- session: with sso_enforced only an owner's counts, a temporary one never.
-- disabled is set when every such membership is disabled. A user without one is
-- still found.
SELECT u.id, u.password_hash, m.org_id, (m.disabled_at IS NOT NULL)::bool AS disabled
FROM users u LEFT JOIN membership m ON m.user_id = u.id AND m.support_request_id IS NULL AND (m.role = 'owner'
    OR NOT EXISTS (SELECT 1 FROM org_setting s WHERE s.org_id = m.org_id AND s.sso_enforced))
LEFT JOIN organization o ON o.id = m.org_id
WHERE lower(u.email) = @email
ORDER BY (m.disabled_at IS NOT NULL), (o.state <> 'active'), m.created_at
LIMIT 1;

-- name: CreateSession :execrows
-- No row is inserted unless the membership exists, is enabled and has not expired.
-- idp_domain: the domain of the user's email when an identity provider of the
-- organization opens the session, else NULL. idp_bound (migration 00783): such
-- a session while there is another organization, unless this one verified the
-- domain; orgstate.AdminRemains counts on the same condition. Runs as
-- werbot_system: werbot_app sees no other organization.
INSERT INTO user_session (token_hash, user_id, org_id, expires_at, ip, user_agent, idp_bound)
SELECT @token_hash, m.user_id, m.org_id, now() + interval '7 days', @ip, @user_agent,
    sqlc.narg(idp_domain)::text IS NOT NULL AND EXISTS (SELECT 1 FROM organization o WHERE o.id <> m.org_id)
    AND NOT EXISTS (SELECT 1 FROM org_domain d WHERE d.org_id = m.org_id AND d.domain = sqlc.narg(idp_domain) AND d.verified_at IS NOT NULL)
FROM membership m WHERE m.org_id = @org_id AND m.user_id = @user_id AND m.disabled_at IS NULL
    AND (m.expires_at IS NULL OR m.expires_at > now());

-- name: ExtendSession :exec
UPDATE user_session SET last_seen_at = now(), expires_at = now() + interval '7 days'
WHERE id = @id AND org_id = @org_id;

-- name: DeleteSession :exec
DELETE FROM user_session WHERE id = @id AND org_id = @org_id;

-- name: GetSessionInfo :one
SELECT u.id, u.email, u.login, u.name, u.created_at, o.name AS org_name, o.state AS org_state, o.purge_after, o.parent_id, m.role
FROM membership m
JOIN users u ON u.id = m.user_id
JOIN organization o ON o.id = m.org_id
WHERE m.org_id = @org_id AND m.user_id = @user_id;

-- name: GetInviteNames :one
-- The names of an owner invitation: the inviter is no member of the organization.
SELECT o.name AS org_name, u.name AS inviter FROM organization o, users u WHERE o.id = @org_id AND u.id = @user_id;

-- name: GetResetUser :one
-- The reset audit goes to the user's first organization, if any, never to one that
-- only gave temporary access; a user without a password gets no reset.
SELECT u.id, u.name, m.org_id
FROM users u LEFT JOIN membership m ON m.user_id = u.id AND m.support_request_id IS NULL
WHERE lower(u.email) = @email AND u.password_hash <> ''
ORDER BY m.created_at
LIMIT 1;

-- name: UpdateUserPassword :exec
UPDATE users SET password_hash = @password_hash, updated_at = now() WHERE id = @id;

-- name: GetUserOrg :one
SELECT org_id FROM membership WHERE user_id = @user_id AND support_request_id IS NULL ORDER BY created_at LIMIT 1;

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
-- A new email goes through SetUserEmail.
UPDATE users SET name = @name, updated_at = now() WHERE id = @id;

-- name: GetCredentials :one
SELECT email, password_hash FROM users WHERE id = @id;

-- name: DeleteOtherUserSessions :exec
DELETE FROM user_session WHERE user_id = @user_id AND id <> @keep_id;

-- name: LockOrgOwners :many
-- The enabled owners: a disabled owner never counts as the remaining one.
-- Fixed lock order (user_id) keeps concurrent owner changes deadlock-free. NO KEY: what
-- refers to the membership of an owner, such as an open access request, goes on meanwhile.
SELECT user_id FROM membership WHERE org_id = @org_id AND role = 'owner' AND disabled_at IS NULL ORDER BY user_id FOR NO KEY UPDATE;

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
-- A key bound to another organization (bound_org_id) is no key here, and an
-- expired member is no member.
-- team_ids is NULL when the member is in no team, as UserTeams returns no rows.
-- The team sub-select runs with werbot.user_id unset (uuid.Nil: the tunnel's ReadInOrg has no user); team_member is filtered by werbot.org_id only.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM user_ssh_key k
JOIN users u ON u.id = k.user_id
JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE k.fingerprint_sha256 = @fingerprint_sha256 AND (k.bound_org_id IS NULL OR k.bound_org_id = m.org_id)
  AND (m.expires_at IS NULL OR m.expires_at > now());

-- name: LookupLoginUser :one
-- Team sub-select as LookupSSHKeyUser (RLS note there); no expired member.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM users u
JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE u.login = @login AND (m.expires_at IS NULL OR m.expires_at > now());

-- name: LookupUserByID :one
-- ponytail: team sub-select as LookupSSHKeyUser (RLS note there); no expired member.
SELECT u.id, u.login, m.role, (m.disabled_at IS NOT NULL)::bool AS disabled,
       (SELECT array_agg(tm.team_id ORDER BY tm.team_id) FROM team_member tm
        WHERE tm.org_id = m.org_id AND tm.user_id = u.id)::uuid[] AS team_ids
FROM users u
JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE u.id = @user_id AND (m.expires_at IS NULL OR m.expires_at > now());

-- name: ListMembers :many
SELECT u.id, u.email, u.login, u.name, u.created_at, m.role, m.created_at AS joined_at,
       m.disabled_at, coalesce(m.disabled_reason, '')::text AS disabled_reason,
       m.expires_at, m.support_request_id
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
-- support: a temporary member, also an expired one. NO KEY: a change of the role and a
-- disabling keep the key, so an open access request of the member (KEY SHARE) does not hold
-- them up. A session start and a sign-in (SHARE) wait. Who deletes or enables the member
-- goes on with LockMemberAlone.
SELECT role, (disabled_at IS NOT NULL)::bool AS disabled, (support_request_id IS NOT NULL)::bool AS support FROM membership
WHERE org_id = @org_id AND user_id = @user_id FOR NO KEY UPDATE;

-- name: LockMemberAlone :exec
-- After LockMemberRole, in lockAlone: waits also for every transaction that refers to the
-- membership, such as an open access request, so that nothing of it appears afterwards.
SELECT user_id FROM membership WHERE org_id = @org_id AND user_id = @user_id FOR UPDATE;

-- name: SwapLockWait :one
-- Sets how long the transaction waits for each lock from now on, and returns the limit before.
SELECT current_setting('lock_timeout')::text AS was, set_config('lock_timeout', @wait::text, true)::text AS now;

-- name: SwapStatementLimit :one
-- Sets how long each statement of the transaction may take from now on, and returns the limit before.
SELECT current_setting('statement_timeout')::text AS was, set_config('statement_timeout', @wait::text, true)::text AS now;

-- name: UpdateMemberRole :exec
-- Never of a temporary member (errSupportMember).
UPDATE membership SET role = @role WHERE org_id = @org_id AND user_id = @user_id AND support_request_id IS NULL;

-- name: DeleteMembership :exec
DELETE FROM membership WHERE org_id = @org_id AND user_id = @user_id;

-- name: LockMemberAgents :exec
-- The agents the member sponsors, FOR UPDATE before DeleteMembership cascades
-- to them: the cascade deletes cli_session before agent, while a freeze and a
-- run start lock agent before cli_session.
SELECT id FROM agent WHERE org_id = @org_id AND sponsor_user_id = @user_id ORDER BY id FOR UPDATE;

-- name: LockUserMemberships :many
-- The user's memberships in every organization, FOR UPDATE after
-- LockUserOrgOwners and before LockUserAgents, as RemoveMember locks them. Not the
-- temporary ones: whoever ends the access locks them later, after the regular ones and
-- support_end_queue, as support_access_over does.
SELECT org_id, (role = 'owner' AND disabled_at IS NULL)::bool AS owner FROM membership
WHERE user_id = @user_id AND support_request_id IS NULL ORDER BY org_id FOR UPDATE;

-- name: LockUserAgents :exec
-- LockMemberAgents for every organization, before DeleteUser.
SELECT id FROM agent WHERE sponsor_user_id = @user_id ORDER BY org_id, id FOR UPDATE;

-- name: LockUserOrgOwners :many
-- Enabled owners of every organization the user belongs to, locked in (org_id,
-- user_id) order: a change of any role there locks them first (LockOrgOwners). NO
-- KEY: rows that refer to the membership of an owner are still inserted meanwhile. Not
-- where the user is temporary: support is never an owner, and the owners there go on.
SELECT m.org_id, m.user_id FROM membership m
WHERE m.role = 'owner' AND m.disabled_at IS NULL AND m.org_id IN (SELECT o.org_id FROM membership o WHERE o.user_id = @user_id AND o.support_request_id IS NULL)
ORDER BY m.org_id, m.user_id FOR NO KEY UPDATE OF m;

-- name: ListOrgMembers :many
-- uuid order equals the order of the lowercase text form. support marks a temporary
-- member of support, also one whose access has expired.
SELECT m.user_id, (m.support_request_id IS NOT NULL)::bool AS support,
       coalesce(array_agg(tm.team_id ORDER BY tm.team_id) FILTER (WHERE tm.team_id IS NOT NULL), '{}')::uuid[] AS team_ids
FROM membership m
LEFT JOIN team_member tm ON tm.org_id = m.org_id AND tm.user_id = m.user_id
WHERE m.org_id = @org_id
GROUP BY m.org_id, m.user_id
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
       llm_base_url, llm_model, (llm_api_key_ciphertext IS NOT NULL)::bool AS llm_key_set, sso_enforced, support_emergency_access, msp_access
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
       llm_base_url, llm_model, (llm_api_key_ciphertext IS NOT NULL)::bool AS llm_key_set, sso_enforced, support_emergency_access, msp_access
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
    support_emergency_access = @support_emergency_access,
    msp_access = @msp_access,
    updated_at = now()
WHERE org_id = @org_id;

-- name: SetOrgLLMKey :exec
UPDATE org_setting SET llm_api_key_ciphertext = sqlc.narg(ciphertext), llm_key_id = sqlc.narg(key_id), updated_at = now()
WHERE org_id = @org_id;

-- name: GetOrgLLM :one
SELECT llm_base_url, llm_model, llm_api_key_ciphertext, llm_key_id FROM org_setting WHERE org_id = @org_id;

-- name: GetMemberRole :one
-- An expired member is no row. removed: the first step of a removal is done (BeginRemoval).
SELECT role, (disabled_at IS NOT NULL)::bool AS disabled, coalesce(disabled_reason = 'removed', false)::bool AS removed FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND (expires_at IS NULL OR expires_at > now());

-- name: IsSharedAccount :one
-- Whether the account is not org_id's alone: the user is a member, also a
-- disabled one, of another organization, or an instance admin. Only
-- werbot_system sees the other organizations.
SELECT (EXISTS (SELECT 1 FROM membership WHERE user_id = @user_id AND org_id <> @org_id)
    OR EXISTS (SELECT 1 FROM users WHERE id = @user_id AND instance_admin))::bool AS shared;
