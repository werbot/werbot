-- The SAML signing key of an organization (К3): the current key and, during a
-- rotation, the next one. The private keys are sealed.

-- name: SAMLKey :one
-- The key of the organization; no row before its first use.
SELECT * FROM saml_idp_key WHERE org_id = @org_id;

-- name: InsertSAMLKey :exec
-- The first key of the organization; nothing changes when it has one already,
-- also from a concurrent call.
INSERT INTO saml_idp_key (org_id, cert_pem, key_ciphertext, key_id)
VALUES (@org_id, @cert_pem, @key_ciphertext, @key_id)
ON CONFLICT (org_id) DO NOTHING;

-- name: SetNextSAMLKey :one
-- Stores the next key, in place of one that waits already.
UPDATE saml_idp_key SET next_cert_pem = @cert_pem::text, next_key_ciphertext = @key_ciphertext::bytea, next_key_id = @key_id::text
WHERE org_id = @org_id
RETURNING *;

-- name: PromoteSAMLKey :one
-- Makes the next key the current one in one statement; no row when there is
-- none or its certificate is not next_cert.
UPDATE saml_idp_key SET cert_pem = next_cert_pem, key_ciphertext = next_key_ciphertext, key_id = next_key_id,
       next_cert_pem = NULL, next_key_ciphertext = NULL, next_key_id = NULL, rotated_at = now()
WHERE org_id = @org_id AND next_cert_pem = @next_cert::text
RETURNING *;

-- name: ConsoleResource :one
-- The type and config of a resource of the organization.
SELECT type, config FROM resource WHERE id = @id AND org_id = @org_id;

-- name: BrowserSessionStart :one
-- When the user signed in: the start of the live browser session; no row when
-- it ended or is not of this user in this organization.
SELECT created_at FROM user_session
WHERE id = @id AND org_id = @org_id AND user_id = @user_id AND expires_at > now();
