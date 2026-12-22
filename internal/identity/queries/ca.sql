-- name: GetOrgCA :one
SELECT generation, ciphertext, key_id, key_store, key_ref, public_key, next_ciphertext, next_key_id, next_key_store, next_key_ref,
       next_public_key, rotation_state, rotation_started_at
FROM org_ca WHERE org_id = @org_id AND purpose = @purpose;

-- name: InsertOrgCA :exec
-- Concurrent first uses race here: the first insert wins, the rest re-read.
INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key)
VALUES (@org_id, @purpose, @ciphertext, @key_id, @public_key)
ON CONFLICT (org_id, purpose) DO NOTHING;

-- name: GetHostCAKeys :one
-- The host CA keys of the gateway snapshot; never creates the CA.
SELECT public_key, next_public_key FROM org_ca WHERE org_id = @org_id AND purpose = 'host';

-- name: TargetCertSession :one
-- An open session of the instance in the organization, no child (its parent
-- has the credential), its resource, the kind
-- of its primary credential and the current target CA key (NULL before the
-- first use). One round trip on the connection path.
SELECT (s.agent_run_id IS NOT NULL)::bool AS agent, r.type, r.config, c.kind AS credential_kind,
       ca.ciphertext AS ca_ciphertext, ca.key_id AS ca_key_id, ca.key_store AS ca_key_store, ca.key_ref AS ca_key_ref,
       ca.public_key AS ca_public_key
FROM session s
JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
LEFT JOIN credential c ON c.resource_id = r.id AND c.org_id = r.org_id AND c.slot = 'primary'
LEFT JOIN org_ca ca ON ca.org_id = s.org_id AND ca.purpose = 'target'
WHERE s.id = @id AND s.org_id = @org_id AND s.gateway_instance_id = @instance_id::uuid AND s.ended_at IS NULL
  AND s.parent_id IS NULL;

-- name: ListOrgCAs :many
-- User, target, then host.
SELECT * FROM org_ca WHERE org_id = @org_id ORDER BY array_position(ARRAY['user', 'target', 'host'], purpose);

-- name: LockOrgCA :one
SELECT * FROM org_ca WHERE org_id = @org_id AND purpose = @purpose FOR UPDATE;

-- name: StartOrgCARotation :one
-- clock_timestamp(), not now(): the rotation starts once the row lock is held,
-- so a renewal committed while Start waited for it stays pending. The next
-- key is sealed (next_ciphertext, next_key_id) or in a key store
-- (next_key_store, next_key_ref).
UPDATE org_ca SET next_ciphertext = @next_ciphertext, next_key_id = sqlc.narg(next_key_id), next_key_store = sqlc.narg(next_key_store),
    next_key_ref = sqlc.narg(next_key_ref), next_public_key = @next_public_key::text,
    rotation_state = 'rotating', rotation_started_at = clock_timestamp()
WHERE org_id = @org_id AND purpose = @purpose
RETURNING *;

-- name: FinishOrgCARotation :one
-- The next key becomes the current one; the old key is dropped.
UPDATE org_ca SET generation = generation + 1, ciphertext = next_ciphertext, key_id = next_key_id, key_store = next_key_store,
    key_ref = next_key_ref, public_key = next_public_key, next_ciphertext = NULL, next_key_id = NULL, next_key_store = NULL,
    next_key_ref = NULL, next_public_key = NULL, rotation_state = 'standby', rotation_started_at = NULL
WHERE org_id = @org_id AND purpose = @purpose AND rotation_state = 'rotating'
RETURNING *;

-- name: HostsPendingRotation :one
-- Non-revoked, unexpired hosts not renewed since the rotation started: a host
-- renewed after it holds both target keys and a next-generation certificate.
SELECT count(*) FROM ssh_host
WHERE org_id = @org_id AND revoked_at IS NULL AND cert_expires_at > now() AND last_renewed_at < @started_at;

-- name: KeyStoreInUse :one
-- A CA key or the AS key of the organization, current or next, is in the
-- key store kind.
SELECT (EXISTS (SELECT 1 FROM org_ca c WHERE c.org_id = @org_id::uuid AND @kind::text IN (c.key_store, c.next_key_store))
    OR EXISTS (SELECT 1 FROM oauth_signing_key k WHERE k.org_id = @org_id::uuid AND @kind::text IN (k.key_store, k.next_key_store)))::bool;

-- name: IsFirstOrganization :one
-- The first organization by creation time (Setup creates it; the embedded
-- gateway joins it) runs the installation.
SELECT coalesce((SELECT id = @org_id::uuid FROM organization ORDER BY created_at LIMIT 1), false)::bool;
