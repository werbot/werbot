-- name: SetGatewayAppsDomain :execrows
UPDATE gateway SET apps_domain = @apps_domain WHERE id = @id AND org_id = @org_id;

-- name: UpsertGatewayTLSCert :exec
INSERT INTO gateway_tls_cert (gateway_id, org_id, cert_pem, key_ciphertext, key_id, not_after)
VALUES (@gateway_id, @org_id, @cert_pem, @key_ciphertext, @key_id, @not_after)
ON CONFLICT (gateway_id) DO UPDATE
SET cert_pem = EXCLUDED.cert_pem, key_ciphertext = EXCLUDED.key_ciphertext, key_id = EXCLUDED.key_id,
    not_after = EXCLUDED.not_after, updated_at = now();

-- name: DeleteGatewayTLSCert :exec
DELETE FROM gateway_tls_cert WHERE gateway_id = @gateway_id AND org_id = @org_id;

-- name: ListGatewayApps :many
-- The apps domain and certificate expiry of every pool of the organization.
SELECT g.id, g.apps_domain, c.not_after
FROM gateway g LEFT JOIN gateway_tls_cert c ON c.gateway_id = g.id AND c.org_id = g.org_id
WHERE g.org_id = @org_id;

-- name: GatewayAppsTLS :one
-- No certificate row: cert_pem, key_ciphertext, key_id and not_after are NULL.
SELECT g.apps_domain, c.cert_pem, c.key_ciphertext, c.key_id, c.not_after
FROM gateway g LEFT JOIN gateway_tls_cert c ON c.gateway_id = g.id AND c.org_id = g.org_id
WHERE g.id = @id AND g.org_id = @org_id;
