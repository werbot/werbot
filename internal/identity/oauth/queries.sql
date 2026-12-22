-- name: GetSigningKey :one
SELECT * FROM oauth_signing_key WHERE id = 1;

-- name: InsertSigningKey :exec
-- Concurrent first uses race here: the first insert wins, the rest re-read.
INSERT INTO oauth_signing_key (id, ciphertext, key_id, public_jwk, crypto_ciphertext, crypto_key_id)
VALUES (1, @ciphertext, @key_id::text, @public_jwk, @crypto_ciphertext, @crypto_key_id::text)
ON CONFLICT (id) DO NOTHING;

-- name: SetSigningCryptoKey :exec
-- Backfills the op CryptoKey once; a concurrent backfill of the same value is a no-op.
UPDATE oauth_signing_key SET crypto_ciphertext = @crypto_ciphertext, crypto_key_id = @crypto_key_id::text
WHERE id = 1 AND crypto_ciphertext IS NULL;

-- name: LockSigningKey :one
SELECT * FROM oauth_signing_key WHERE id = 1 FOR UPDATE;

-- name: StartSigningKeyRotation :one
-- The organization of a key store key holds both keys (one org_id per row).
UPDATE oauth_signing_key SET next_ciphertext = @next_ciphertext, next_key_id = sqlc.narg(next_key_id),
    next_key_store = sqlc.narg(next_key_store), next_key_ref = sqlc.narg(next_key_ref), next_public_jwk = @next_public_jwk,
    org_id = coalesce(sqlc.narg(org_id), org_id), rotation_state = 'rotating', rotation_started_at = @started_at::timestamptz
WHERE id = 1
RETURNING *;

-- name: FinishSigningKeyRotation :one
-- The next key becomes the current one; the old key is dropped, and so is
-- the organization once no key is in a key store.
UPDATE oauth_signing_key SET generation = generation + 1, ciphertext = next_ciphertext, key_id = next_key_id,
    key_store = next_key_store, key_ref = next_key_ref, public_jwk = next_public_jwk,
    org_id = CASE WHEN next_key_ref IS NULL THEN NULL ELSE org_id END,
    next_ciphertext = NULL, next_key_id = NULL, next_key_store = NULL, next_key_ref = NULL, next_public_jwk = NULL,
    rotation_state = 'standby', rotation_started_at = NULL
WHERE id = 1 AND rotation_state = 'rotating'
RETURNING *;

-- name: NotifySigningKeyChanged :exec
SELECT pg_notify(@channel::text, '');

-- name: CreateAuthRequest :one
-- Also drops requests that ended over an hour ago (no cleanup job).
WITH gc AS (DELETE FROM oauth_auth_request WHERE expires_at < now() - interval '1 hour')
INSERT INTO oauth_auth_request (client_id, client_kind, resource, redirect_uri, code_challenge, scopes, state, nonce, client_hostname, client_ip, expires_at)
VALUES (@client_id, @client_kind, @resource, @redirect_uri, @code_challenge, @scopes, @state, @nonce, @client_hostname, @client_ip, now() + interval '10 minutes')
RETURNING id;

-- name: GetAuthRequest :one
-- No expiry filter: op needs redirect_uri to report an ended request.
SELECT id, client_id, client_kind, resource, agent_id, redirect_uri, code_challenge, scopes, state, nonce, user_id, org_id,
       (user_id IS NOT NULL AND expires_at > now())::bool AS done
FROM oauth_auth_request WHERE id = @id;

-- name: GetAuthRequestByCode :one
SELECT id, client_id, client_kind, resource, agent_id, redirect_uri, code_challenge, scopes, state, nonce, user_id, org_id,
       (user_id IS NOT NULL AND expires_at > now())::bool AS done
FROM oauth_auth_request WHERE code_hash = @code_hash AND expires_at > now();

-- name: SaveAuthCode :execrows
UPDATE oauth_auth_request SET code_hash = @code_hash
WHERE id = @id AND user_id IS NOT NULL AND expires_at > now();

-- name: DeleteAuthRequest :exec
DELETE FROM oauth_auth_request WHERE id = @id;

-- name: GetPendingAuthRequest :one
-- client_hostname of a URL client is its client_name (CreateAuthRequest).
-- An application's request has no consent page: GetPendingAppRequest.
SELECT client_id, client_hostname, client_ip, scopes, client_kind, redirect_uri FROM oauth_auth_request
WHERE id = @id AND user_id IS NULL AND expires_at > now()
  AND client_kind <> 'app';

-- name: ApproveAuthRequest :execrows
-- agent_id: the agent a URL client acts as; NULL for werbot-cli.
UPDATE oauth_auth_request SET user_id = @user_id, org_id = @org_id, agent_id = sqlc.narg(agent_id)::uuid
WHERE id = @id AND user_id IS NULL AND expires_at > now();

-- name: DenyAuthRequest :execrows
-- The callback then sees an unfinished request: interaction_required.
-- An application's request: DenyAppRequest.
UPDATE oauth_auth_request SET expires_at = now()
WHERE id = @id AND user_id IS NULL AND expires_at > now()
  AND client_kind <> 'app';

-- name: ConsumeAuthRequest :one
-- Of concurrent exchanges of one code exactly one deletes the row.
DELETE FROM oauth_auth_request
WHERE id = @id AND code_hash = @code_hash AND user_id IS NOT NULL AND expires_at > now()
RETURNING user_id, org_id, client_id, client_hostname, client_ip, agent_id;

-- name: CreateCLISession :one
-- Lifetimes come from the organization's settings; no row, no session.
-- agent_id: an MCP client session.
INSERT INTO cli_session (org_id, user_id, client_id, hostname, ip, refresh_hash, agent_id, expires_at, absolute_expires_at)
SELECT s.org_id, @user_id, @client_id, @hostname, @ip, @refresh_hash, sqlc.narg(agent_id)::uuid, now() + s.cli_session_ttl, now() + s.cli_session_max
FROM org_setting s WHERE s.org_id = @org_id
RETURNING id;

-- name: CreateDeviceCode :exec
-- Also drops codes that ended over an hour ago (no cleanup job).
WITH gc AS (DELETE FROM oauth_device_code WHERE expires_at < now() - interval '1 hour')
INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, client_hostname, client_ip, expires_at)
VALUES (@device_code_hash, @user_code, @client_id, @scopes, @client_hostname, @client_ip, @expires_at);

-- name: PollDeviceCode :one
-- prev_poll_at is the poll before this one (slow_down under 5 s).
WITH prev AS (
    SELECT c.id, c.last_poll_at FROM oauth_device_code c
    WHERE c.device_code_hash = @device_code_hash AND c.client_id = @client_id
)
UPDATE oauth_device_code d SET last_poll_at = now()
FROM prev WHERE d.id = prev.id
RETURNING d.id, d.status, d.scopes, d.user_id, d.org_id, d.expires_at, (d.expires_at > now())::bool AS live,
    d.last_poll_at, prev.last_poll_at AS prev_poll_at;

-- name: ConsumeDeviceCode :one
-- Of concurrent polls of one approved code exactly one marks it used.
-- Same columns as ConsumeAuthRequest.
UPDATE oauth_device_code SET status = 'used'
WHERE id = @id AND status = 'approved' AND expires_at > now()
RETURNING user_id, org_id, client_id, client_hostname, client_ip, NULL::uuid AS agent_id;

-- name: GetPendingDeviceCode :one
SELECT client_id, client_hostname, client_ip, scopes FROM oauth_device_code
WHERE user_code = @user_code AND status = 'pending' AND expires_at > now();

-- name: ApproveDeviceCode :execrows
UPDATE oauth_device_code SET status = 'approved', user_id = @user_id, org_id = @org_id
WHERE user_code = @user_code AND status = 'pending' AND expires_at > now();

-- name: DenyDeviceCode :execrows
UPDATE oauth_device_code SET status = 'denied'
WHERE user_code = @user_code AND status = 'pending' AND expires_at > now();

-- name: GetLiveCLISession :one
-- The session of a refresh token, if live under the current settings and
-- its member enabled. agent_id with client_id werbot-cli: an agent profile;
-- with a URL client_id: an MCP client session.
SELECT c.id, c.org_id, c.user_id, c.client_id, c.agent_id FROM cli_session c
JOIN org_setting s ON s.org_id = c.org_id
JOIN membership m ON m.org_id = c.org_id AND m.user_id = c.user_id AND m.disabled_at IS NULL
WHERE c.refresh_hash = @refresh_hash AND c.revoked_at IS NULL AND c.expires_at > now()
  AND c.absolute_expires_at > now() AND c.created_at + s.cli_session_max > now();

-- name: RevokeReusedCLISession :one
-- The refresh token before the last rotation came back: end the session.
UPDATE cli_session SET revoked_at = now(), revoke_reason = 'refresh_reuse'
WHERE prev_refresh_hash = @prev_refresh_hash AND revoked_at IS NULL
RETURNING id, org_id;

-- name: RotateCLISession :execrows
-- Of concurrent rotations of one token exactly one matches refresh_hash.
UPDATE cli_session c SET prev_refresh_hash = c.refresh_hash, refresh_hash = @new_hash, last_used_at = now(),
    expires_at = least(now() + s.cli_session_ttl, c.absolute_expires_at, c.created_at + s.cli_session_max)
FROM org_setting s
WHERE c.id = @id AND s.org_id = c.org_id AND c.refresh_hash = @refresh_hash AND c.revoked_at IS NULL;

-- name: GetCLISessionByRefresh :one
SELECT id, user_id FROM cli_session WHERE refresh_hash = @refresh_hash AND client_id = @client_id;

-- name: LogoutCLISession :one
UPDATE cli_session SET revoked_at = now(), revoke_reason = 'logout'
WHERE id = @id AND user_id = @user_id AND revoked_at IS NULL
RETURNING org_id;

-- name: LiveCLISessionMember :one
-- A token exchange subject: its werbot-cli session is live and its user an
-- enabled member; an agent profile also names its agent. An MCP client
-- session is never a subject.
SELECT c.id, c.agent_id, a.name AS agent_name FROM cli_session c
JOIN membership m ON m.org_id = c.org_id AND m.user_id = c.user_id AND m.disabled_at IS NULL
LEFT JOIN agent a ON a.id = c.agent_id AND a.org_id = c.org_id
WHERE c.id = @id AND c.org_id = @org_id AND c.user_id = @user_id AND c.client_id = 'werbot-cli'
  AND c.revoked_at IS NULL AND c.expires_at > now() AND c.absolute_expires_at > now();

-- name: LockProfileAgent :one
-- An agent profile is created under the agent's row lock: its sponsor and
-- status and the organization's cli_session_max.
SELECT a.name, a.sponsor_user_id, a.status, extract(epoch FROM s.cli_session_max)::bigint AS max_secs
FROM agent a JOIN org_setting s ON s.org_id = a.org_id
WHERE a.id = @id AND a.org_id = @org_id
FOR UPDATE OF a;

-- name: CountAgentProfiles :one
-- Live profiles of an agent; after LockProfileAgent, so this statement's
-- snapshot sees every profile committed before the lock.
-- ponytail: the live cli_session predicate is repeated in GetLiveCLISession,
-- here and ListAgentProfiles; a live_cli_session view would hold it once.
SELECT count(*) FROM cli_session c
JOIN org_setting s ON s.org_id = c.org_id
WHERE c.org_id = @org_id AND c.agent_id = @agent_id::uuid AND c.client_id = 'werbot-cli' AND c.revoked_at IS NULL
  AND c.expires_at > now() AND c.absolute_expires_at > now() AND c.created_at + s.cli_session_max > now();

-- name: CreateAgentProfile :one
-- Idle past cli_session_ttl or older than ttl, the profile ends.
INSERT INTO cli_session (org_id, user_id, client_id, hostname, ip, refresh_hash, agent_id, expires_at, absolute_expires_at)
SELECT s.org_id, @user_id, 'werbot-cli', @hostname, @ip, @refresh_hash, @agent_id::uuid,
       least(now() + s.cli_session_ttl, now() + make_interval(secs => @ttl_secs::float8)),
       now() + make_interval(secs => @ttl_secs::float8)
FROM org_setting s WHERE s.org_id = @org_id
RETURNING id, created_at, last_used_at, expires_at, absolute_expires_at;

-- name: ListAgentProfiles :many
-- Live agent profiles, of one sponsor and one agent when given.
SELECT c.id, a.id AS agent_id, a.name AS agent_name, c.user_id, c.hostname, c.created_at, c.last_used_at, c.expires_at, c.absolute_expires_at
FROM cli_session c
JOIN agent a ON a.id = c.agent_id AND a.org_id = c.org_id
JOIN org_setting s ON s.org_id = c.org_id
WHERE c.org_id = @org_id AND c.client_id = 'werbot-cli' AND c.revoked_at IS NULL AND c.expires_at > now()
  AND c.absolute_expires_at > now() AND c.created_at + s.cli_session_max > now()
  AND (sqlc.narg(sponsor_user_id)::uuid IS NULL OR c.user_id = sqlc.narg(sponsor_user_id))
  AND (sqlc.narg(agent_id)::uuid IS NULL OR c.agent_id = sqlc.narg(agent_id))
ORDER BY c.created_at DESC;

-- name: RevokeAgentProfile :one
-- A manager revokes any profile of the organization, others only their own.
UPDATE cli_session SET revoked_at = now(), revoke_reason = 'revoked'
WHERE id = @id AND org_id = @org_id AND agent_id IS NOT NULL AND client_id = 'werbot-cli' AND revoked_at IS NULL
  AND (@manager::bool OR user_id = @user_id)
RETURNING agent_id;

-- name: RevokeProfilesOfAgent :many
-- Every session of the agent, its MCP client sessions included.
UPDATE cli_session SET revoked_at = now(), revoke_reason = @reason::text
WHERE org_id = @org_id AND agent_id = @agent_id::uuid AND revoked_at IS NULL
RETURNING id;

-- name: GetClientMetadata :one
-- A cached client metadata document; a failed fetch (document NULL) is never served.
SELECT document FROM oauth_client_metadata
WHERE client_id = @client_id AND document IS NOT NULL AND expires_at > now();

-- name: SaveClientMetadata :exec
-- A fetched document for ttl_secs, or a failed fetch (document NULL, error)
-- with ttl_secs 0: recorded, already expired.
INSERT INTO oauth_client_metadata (client_id, document, fetched_at, expires_at, error)
VALUES (@client_id, sqlc.narg(document)::jsonb, now(), now() + make_interval(secs => @ttl_secs::float8), sqlc.narg(error)::text)
ON CONFLICT (client_id) DO UPDATE SET document = excluded.document, fetched_at = excluded.fetched_at,
    expires_at = excluded.expires_at, error = excluded.error;

-- name: GCClientMetadata :execrows
DELETE FROM oauth_client_metadata WHERE expires_at < now() - interval '1 day';

-- name: InsertAppClient :one
-- The client of an application of the organization; no row when the resource
-- has one already (also from a concurrent call) or is not the organization's.
INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris, pkce)
SELECT r.org_id, r.id, @client_id, @secret_ciphertext, @key_id, @redirect_uris, @pkce
FROM resource r WHERE r.id = @resource_id AND r.org_id = @org_id
ON CONFLICT (resource_id) DO NOTHING
RETURNING *;

-- name: UpdateAppClient :one
-- pkce NULL keeps the stored rule.
UPDATE oidc_app_client SET redirect_uris = @redirect_uris, pkce = coalesce(sqlc.narg(pkce)::boolean, pkce)
WHERE resource_id = @resource_id AND org_id = @org_id
RETURNING *;

-- name: GetAppClient :one
SELECT * FROM oidc_app_client WHERE resource_id = @resource_id AND org_id = @org_id;

-- name: RotateAppClientSecret :one
UPDATE oidc_app_client SET secret_ciphertext = @secret_ciphertext, key_id = @key_id, rotated_at = now()
WHERE resource_id = @resource_id AND org_id = @org_id
RETURNING client_id;

-- name: DeleteAppClient :one
DELETE FROM oidc_app_client WHERE resource_id = @resource_id AND org_id = @org_id
RETURNING client_id;

-- name: GetAppClientByClientID :one
SELECT * FROM oidc_app_client WHERE client_id = @client_id;

-- name: GetAppClientByID :one
SELECT * FROM oidc_app_client WHERE id = @id;

-- name: GetPendingAppRequest :one
-- The pending request of an application client; no row for another kind.
SELECT client_id, redirect_uri, state FROM oauth_auth_request
WHERE id = @id AND client_kind = 'app' AND user_id IS NULL AND expires_at > now();

-- name: DenyAppRequest :execrows
UPDATE oauth_auth_request SET expires_at = now()
WHERE id = @id AND client_kind = 'app' AND user_id IS NULL AND expires_at > now();
