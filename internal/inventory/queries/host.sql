-- name: CreateHostJoinToken :one
INSERT INTO host_join_token (org_id, name, token_hash, labels, max_uses, expires_at, created_by)
VALUES (@org_id, @name, @token_hash, @labels, sqlc.narg(max_uses)::int,
        now() + make_interval(secs => @ttl_seconds::float8), @created_by)
RETURNING id, name, labels, uses, max_uses, expires_at, revoked_at, created_by, created_at;

-- name: ListHostJoinTokens :many
SELECT id, name, labels, uses, max_uses, expires_at, revoked_at, created_by, created_at
FROM host_join_token
WHERE org_id = @org_id
ORDER BY created_at, id;

-- name: RevokeHostJoinToken :one
-- revoked_now: this transaction set revoked_at (an earlier revoke has an earlier time).
UPDATE host_join_token SET revoked_at = coalesce(revoked_at, now())
WHERE id = @id AND org_id = @org_id
RETURNING (revoked_at = now())::bool AS revoked_now;

-- name: FindHostJoinToken :one
-- The public Enroll finds a live token by its hash, without a lock; the
-- organization comes from the row. Exhaustion is checked by the caller: it
-- bounds new hosts only.
SELECT id, org_id, labels, uses, max_uses FROM host_join_token
WHERE token_hash = @token_hash AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now());

-- name: LockHostJoinToken :one
-- FindHostJoinToken again, locked for the enrollment transaction.
SELECT id, org_id, labels, uses, max_uses FROM host_join_token
WHERE token_hash = @token_hash AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
FOR UPDATE;

-- name: SpendHostJoinToken :exec
UPDATE host_join_token SET uses = uses + 1 WHERE id = @id AND org_id = @org_id;

-- name: LockOrgHosts :exec
-- Enrollments of one organization run one at a time, so the principal check
-- and the insert see each other. Namespace WHST, apart from the pool lock (WERB).
SELECT pg_advisory_xact_lock(1464357716, hashtext(CAST(@org_id::uuid AS text)));

-- name: FindSSHHostByKey :one
SELECT id, cert_serial, resource_id, revoked_at FROM ssh_host
WHERE org_id = @org_id AND host_key_fingerprint = @host_key_fingerprint;

-- name: LockSSHHostByKey :one
SELECT id, cert_serial, resource_id, revoked_at FROM ssh_host
WHERE org_id = @org_id AND host_key_fingerprint = @host_key_fingerprint
FOR UPDATE;

-- name: SSHHostSerialTaken :one
SELECT EXISTS (SELECT 1 FROM ssh_host WHERE org_id = @org_id AND cert_serial = @cert_serial);

-- name: HostPrincipalOwner :one
-- A principal of the request held by another non-revoked host of the organization.
SELECT p.principal::text AS principal, h.hostname
FROM ssh_host h CROSS JOIN LATERAL unnest(h.principals) AS p(principal)
WHERE h.org_id = @org_id AND h.revoked_at IS NULL AND h.host_key_fingerprint <> @host_key_fingerprint
  AND p.principal = ANY(@principals::text[])
ORDER BY h.enrolled_at, p.principal
LIMIT 1;

-- name: InsertSSHHost :one
-- No row: a concurrent enrollment took the serial.
INSERT INTO ssh_host (org_id, hostname, principals, host_key, host_key_fingerprint, cert_serial,
                      cert_expires_at, ca_generation, join_token_id)
VALUES (@org_id, @hostname, @principals, @host_key, @host_key_fingerprint, @cert_serial,
        @cert_expires_at, @ca_generation, @join_token_id)
ON CONFLICT (org_id, cert_serial) DO NOTHING
RETURNING id;

-- name: UpdateEnrolledSSHHost :exec
UPDATE ssh_host SET hostname = @hostname, principals = @principals, cert_expires_at = @cert_expires_at,
                    ca_generation = @ca_generation, last_renewed_at = now()
WHERE id = @id AND org_id = @org_id;

-- name: SetSSHHostResource :exec
UPDATE ssh_host SET resource_id = @resource_id WHERE id = @id AND org_id = @org_id;
