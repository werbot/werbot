-- name: GetOrgCA :one
SELECT generation, ciphertext, key_id, public_key, next_ciphertext, next_key_id, next_public_key, rotation_state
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
-- An open session of the instance in the organization, its resource, the kind
-- of its primary credential and the current target CA key (NULL before the
-- first use). One round trip on the connection path.
SELECT (s.agent_run_id IS NOT NULL)::bool AS agent, r.type, r.config, c.kind AS credential_kind,
       ca.ciphertext AS ca_ciphertext, ca.key_id AS ca_key_id, ca.public_key AS ca_public_key
FROM session s
JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
LEFT JOIN credential c ON c.resource_id = r.id AND c.org_id = r.org_id AND c.slot = 'primary'
LEFT JOIN org_ca ca ON ca.org_id = s.org_id AND ca.purpose = 'target'
WHERE s.id = @id AND s.org_id = @org_id AND s.gateway_instance_id = @instance_id::uuid AND s.ended_at IS NULL;
