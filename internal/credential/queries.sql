-- name: UpsertCredential :execrows
-- The DO UPDATE only touches a row of the same organization.
INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
VALUES (@org_id, @resource_id, @kind, @ciphertext, @key_id, @slot)
ON CONFLICT (resource_id, slot) DO UPDATE
SET kind = EXCLUDED.kind, ciphertext = EXCLUDED.ciphertext, key_id = EXCLUDED.key_id, updated_at = now()
WHERE credential.org_id = EXCLUDED.org_id;

-- name: DeleteCredential :execrows
DELETE FROM credential WHERE resource_id = @resource_id AND org_id = @org_id AND slot = @slot;

-- name: GetCredential :one
SELECT kind, ciphertext, key_id, updated_at FROM credential WHERE resource_id = @resource_id AND org_id = @org_id AND slot = @slot;

-- name: ListCredentialKinds :many
SELECT resource_id, kind FROM credential WHERE org_id = @org_id AND slot = @slot AND resource_id = ANY(@resource_ids::uuid[]);

-- name: SetAgentReadonlyStatus :exec
-- The verification state of the agent_readonly slot; resource.updated_at is
-- part of the check version and stays. The resource trigger notifies the snapshot.
UPDATE resource SET agent_readonly_status = @status, agent_readonly_detail = ''
WHERE id = @resource_id AND org_id = @org_id;

-- name: UpsertUpstreamToken :one
-- The tokens of a member at the authorization server of an mcp resource;
-- expires_at is counted on the database clock. The DO UPDATE only touches a
-- row of the same organization.
INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, refresh_ciphertext, key_id, expires_at, scopes)
VALUES (@org_id, @user_id, @resource_id, @client_id, @issuer, @access_ciphertext, @refresh_ciphertext, @key_id,
    now() + make_interval(secs => @expires_in::bigint), @scopes)
ON CONFLICT (user_id, resource_id) DO UPDATE
SET client_id = EXCLUDED.client_id, issuer = EXCLUDED.issuer, access_ciphertext = EXCLUDED.access_ciphertext,
    refresh_ciphertext = EXCLUDED.refresh_ciphertext, key_id = EXCLUDED.key_id, expires_at = EXCLUDED.expires_at,
    scopes = EXCLUDED.scopes, updated_at = now()
WHERE mcp_upstream_token.org_id = EXCLUDED.org_id
RETURNING expires_at;

-- name: GetUpstreamToken :one
-- A token read without the row lock: fresh is valid for over 60s more,
-- recent was written in the last 30s, valid has not expired (all on the
-- database clock).
SELECT client_id, issuer, access_ciphertext, refresh_ciphertext, key_id, expires_at, scopes,
    (expires_at > now() + interval '60 seconds')::bool AS fresh,
    (updated_at > now() - interval '30 seconds')::bool AS recent,
    (expires_at > now())::bool AS valid
FROM mcp_upstream_token
WHERE org_id = @org_id AND user_id = @user_id AND resource_id = @resource_id;

-- name: LockUpstreamToken :one
-- GetUpstreamToken under the row lock: serialises refreshes of one token.
SELECT client_id, issuer, access_ciphertext, refresh_ciphertext, key_id, expires_at, scopes,
    (expires_at > now() + interval '60 seconds')::bool AS fresh,
    (updated_at > now() - interval '30 seconds')::bool AS recent,
    (expires_at > now())::bool AS valid
FROM mcp_upstream_token
WHERE org_id = @org_id AND user_id = @user_id AND resource_id = @resource_id
FOR UPDATE;

-- name: DeleteUpstreamToken :execrows
DELETE FROM mcp_upstream_token WHERE org_id = @org_id AND user_id = @user_id AND resource_id = @resource_id;

-- name: ListUpstreamTokens :many
SELECT resource_id, expires_at, scopes FROM mcp_upstream_token WHERE org_id = @org_id AND user_id = @user_id;
