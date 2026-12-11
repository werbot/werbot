-- name: UpsertCredential :execrows
-- The DO UPDATE only touches a row of the same organization. A row holds a
-- sealed value or a ref: writing one clears the other. username is set only
-- in the admin slot (credential_username_check).
INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, ref, slot, username)
VALUES (@org_id, @resource_id, @kind, @ciphertext, @key_id, @ref, @slot, @username)
ON CONFLICT (resource_id, slot) DO UPDATE
SET kind = EXCLUDED.kind, ciphertext = EXCLUDED.ciphertext, key_id = EXCLUDED.key_id, ref = EXCLUDED.ref,
    username = EXCLUDED.username, updated_at = now()
WHERE credential.org_id = EXCLUDED.org_id;

-- name: DeleteCredential :execrows
DELETE FROM credential WHERE resource_id = @resource_id AND org_id = @org_id AND slot = @slot;

-- name: GetCredential :one
SELECT kind, ciphertext, key_id, ref, username, updated_at FROM credential WHERE resource_id = @resource_id AND org_id = @org_id AND slot = @slot;

-- name: ListCredentialKinds :many
SELECT resource_id, kind FROM credential WHERE org_id = @org_id AND slot = @slot AND resource_id = ANY(@resource_ids::uuid[]);

-- name: ListCredentialAdmins :many
SELECT resource_id, kind, username FROM credential
WHERE org_id = @org_id AND slot = 'admin' AND resource_id = ANY(@resource_ids::uuid[]);

-- name: GetResourceType :one
SELECT type FROM resource WHERE id = @resource_id AND org_id = @org_id;

-- name: ListCredentialRefs :many
SELECT resource_id, slot, ref::text AS ref FROM credential
WHERE org_id = @org_id AND ref IS NOT NULL AND resource_id = ANY(@resource_ids::uuid[]);

-- name: GetResourcePool :one
SELECT gateway_id FROM resource WHERE id = @resource_id AND org_id = @org_id;

-- name: ShareRefStore :one
-- The store a new ref names. FOR SHARE: a concurrent DeleteSecretStore
-- either waits and then sees the ref, or deletes first and this finds no row.
SELECT kind, kv_mounts, pool_ids, auth_method, auth_config FROM secret_store WHERE org_id = @org_id AND name = @name FOR SHARE;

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

-- Secret stores (stage 25): SecretStoreService and the gateway tunnel. Every
-- query filters by org_id; a store name matches ^[a-z0-9-]{1,63}$, so it
-- holds no LIKE wildcard.

-- name: ListSecretStores :many
-- The sealed auth secret stays in the table: only its presence is read.
SELECT id, name, kind, address, namespace, ca_pem, kv_mounts, auth_method, auth_config, pool_ids,
    (auth_secret_ciphertext IS NOT NULL)::bool AS has_auth_secret, created_at
FROM secret_store
WHERE org_id = @org_id AND (sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id))
ORDER BY name;

-- name: CountOrgPools :one
SELECT count(*) FROM gateway WHERE org_id = @org_id AND id = ANY(@ids::uuid[]);

-- name: CreateSecretStore :one
INSERT INTO secret_store (org_id, name, kind, address, namespace, ca_pem, kv_mounts, auth_method, auth_config,
    auth_secret_ciphertext, key_id, pool_ids, created_by)
VALUES (@org_id, @name, @kind, @address, @namespace, @ca_pem, @kv_mounts, @auth_method, @auth_config,
    @auth_secret_ciphertext, @key_id, @pool_ids, @created_by)
RETURNING id;

-- name: LockSecretStore :one
-- Update and Delete hold the row: a concurrent SetRef of the store waits.
SELECT name, kind, address, ca_pem, auth_method, auth_config, auth_secret_ciphertext, key_id FROM secret_store
WHERE id = @id AND org_id = @org_id FOR UPDATE;

-- name: UpdateSecretStore :exec
UPDATE secret_store SET address = @address, namespace = @namespace, ca_pem = @ca_pem, kv_mounts = @kv_mounts,
    auth_method = @auth_method, auth_config = @auth_config, auth_secret_ciphertext = @auth_secret_ciphertext,
    key_id = @key_id, pool_ids = @pool_ids
WHERE id = @id AND org_id = @org_id;

-- name: SecretStoreInUse :one
-- A ref of any scheme names its store first: <scheme>://<store>/...
SELECT EXISTS (SELECT 1 FROM credential WHERE org_id = @org_id AND split_part(ref, '://', 2) LIKE @name::text || '/%');

-- name: DeleteSecretStore :exec
DELETE FROM secret_store WHERE id = @id AND org_id = @org_id;

-- name: ListPoolSecretStores :many
-- The stores offered to a pool, each with the resources of that pool holding
-- a ref to it, ascending.
SELECT s.id, s.name, s.kind, s.address, s.namespace, s.ca_pem, s.kv_mounts, s.auth_method, s.auth_config, coalesce((
        SELECT array_agg(DISTINCT c.resource_id ORDER BY c.resource_id)
        FROM credential c JOIN resource r ON r.id = c.resource_id AND r.org_id = c.org_id
        WHERE c.org_id = s.org_id AND r.gateway_id = @pool_id::uuid AND split_part(c.ref, '://', 2) LIKE s.name || '/%'
    ), '{}')::uuid[] AS resource_ids
FROM secret_store s
WHERE s.org_id = @org_id AND @pool_id::uuid = ANY(s.pool_ids)
ORDER BY s.name;

-- name: GetPoolSecretStore :one
SELECT name, kind, address, namespace, ca_pem, kv_mounts, auth_method, auth_config, auth_secret_ciphertext, key_id
FROM secret_store
WHERE id = @id AND org_id = @org_id AND @pool_id::uuid = ANY(pool_ids);

-- Workload CA (stage 34): one P-256 CA per organization, created on first use.

-- name: GetWorkloadCA :one
SELECT cert_pem, ciphertext, key_id FROM workload_ca WHERE org_id = @org_id;

-- name: InsertWorkloadCA :execrows
-- A concurrent first use inserts nothing and reads the winner's row.
INSERT INTO workload_ca (org_id, cert_pem, ciphertext, key_id) VALUES (@org_id, @cert_pem, @ciphertext, @key_id)
ON CONFLICT (org_id) DO NOTHING;

-- name: GetCredentialInfo :one
-- A credential of a resource of the pool gateway_id with its version time:
-- the later of the credential's and the resource's updated_at (the version
-- of GetProbeCredential).
SELECT c.id, c.kind, c.username, (c.ref IS NOT NULL)::bool AS has_ref, greatest(c.updated_at, r.updated_at)::timestamptz AS version_at
FROM credential c JOIN resource r ON r.id = c.resource_id AND r.org_id = c.org_id
WHERE c.org_id = @org_id AND c.resource_id = @resource_id AND c.slot = @slot AND r.gateway_id = @gateway_id::uuid;

-- name: LockCredentialInfo :one
-- GetCredentialInfo under the credential row lock, which serialises Replace,
-- and a share lock of the resource row: a resource edit waits for the
-- commit, so the version checked stays the version until then.
SELECT c.id, c.kind, c.username, (c.ref IS NOT NULL)::bool AS has_ref, greatest(c.updated_at, r.updated_at)::timestamptz AS version_at
FROM credential c JOIN resource r ON r.id = c.resource_id AND r.org_id = c.org_id
WHERE c.org_id = @org_id AND c.resource_id = @resource_id AND c.slot = @slot AND r.gateway_id = @gateway_id::uuid
FOR UPDATE OF c FOR SHARE OF r;

-- name: ReplaceCredentialValue :exec
-- A new sealed value of a stored credential; clock_timestamp, not the
-- transaction start, so the version always grows.
UPDATE credential SET ciphertext = @ciphertext, key_id = @key_id, updated_at = clock_timestamp()
WHERE id = @id AND org_id = @org_id;
