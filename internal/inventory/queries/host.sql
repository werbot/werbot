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

-- name: GetSSHHostForRenew :one
-- The public BeginRenew and Renew find the host by id alone; the organization
-- comes from the row.
SELECT org_id, host_key, principals, cert_serial, revoked_at FROM ssh_host WHERE id = @id;

-- name: LockSSHHostForRenew :one
SELECT org_id, host_key, principals, cert_serial, revoked_at FROM ssh_host
WHERE id = @id AND org_id = @org_id
FOR UPDATE;

-- name: DeleteExpiredRenewNonces :exec
-- Only this host's expired nonces: BeginRenew is public (G16).
DELETE FROM host_renew_nonce WHERE host_id = @host_id AND expires_at < now();

-- name: InsertRenewNonce :exec
INSERT INTO host_renew_nonce (host_id, nonce, expires_at)
VALUES (@host_id, @nonce, now() + make_interval(secs => @ttl_seconds::float8));

-- name: ConsumeRenewNonce :execrows
-- A nonce is good once, for its own host, until it expires.
DELETE FROM host_renew_nonce
WHERE host_id = @host_id AND nonce = @nonce AND expires_at > now();

-- name: RenewSSHHost :exec
UPDATE ssh_host SET cert_expires_at = @cert_expires_at, ca_generation = @ca_generation, last_renewed_at = now()
WHERE id = @id AND org_id = @org_id;

-- name: RevokeSSHHost :one
-- revoked_now: this transaction set revoked_at; an earlier revoke keeps its
-- time and fires no trigger.
UPDATE ssh_host SET revoked_at = coalesce(revoked_at, now())
WHERE id = @id AND org_id = @org_id
RETURNING cert_serial, (revoked_at = now())::bool AS revoked_now;

-- name: ListSSHHosts :many
-- renew_pending: a target or host CA of the organization is rotating and this
-- live host was not renewed since the rotation started (the hosts
-- FinishRotation waits for; hosts hold no user CA key).
SELECT h.id, h.hostname, h.principals, h.host_key_fingerprint, h.cert_serial, h.cert_expires_at,
       h.ca_generation, h.last_renewed_at, h.resource_id, h.revoked_at, h.enrolled_at,
       (h.revoked_at IS NULL AND h.cert_expires_at > now() AND EXISTS (
           SELECT 1 FROM org_ca c
           WHERE c.org_id = h.org_id AND c.purpose IN ('target', 'host') AND c.rotation_state = 'rotating'
               AND h.last_renewed_at < c.rotation_started_at
       ))::bool AS renew_pending
FROM ssh_host h
WHERE h.org_id = @org_id
ORDER BY h.enrolled_at, h.id;

-- name: RevokedSSHHostSerials :one
-- Serials of revoked hosts whose last certificate is still valid, ascending.
SELECT coalesce(array_agg(cert_serial ORDER BY cert_serial), '{}')::bigint[] AS serials
FROM ssh_host
WHERE org_id = @org_id AND revoked_at IS NOT NULL AND cert_expires_at > now();

-- name: LockExpiringSSHHosts :many
-- Live hosts whose certificate expires within the window and whose expiry
-- was not noticed yet, across all organizations (G6). The lock makes a
-- concurrent run wait and then skip the rows this one noticed. A blocked
-- organization hears of its hosts when it is not blocked any more.
SELECT id, org_id, hostname, cert_expires_at FROM ssh_host
WHERE revoked_at IS NULL AND cert_expires_at > now()
  AND NOT EXISTS (SELECT 1 FROM organization o WHERE o.id = ssh_host.org_id AND o.state = 'blocked')
  AND cert_expires_at <= now() + make_interval(secs => @window_seconds::float8)
  AND expiry_notice_for IS DISTINCT FROM cert_expires_at
ORDER BY org_id, cert_expires_at, hostname
FOR UPDATE;

-- name: OrgManagerEmails :many
-- The enabled owners and admins, without support.
SELECT DISTINCT u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role IN ('owner', 'admin') AND m.disabled_at IS NULL AND m.support_request_id IS NULL
ORDER BY u.email;

-- name: MarkSSHHostsNoticed :exec
UPDATE ssh_host SET expiry_notice_for = cert_expires_at WHERE id = ANY(@ids::uuid[]);

-- name: LockOrgCAs :many
-- The organization's target and host CA keys, share-locked by an Enroll or
-- Renew transaction so a rotation cannot start or finish before it commits
-- (Ruling T4-a). Lock order: token row, org host lock, org_ca rows, ssh_host row.
SELECT purpose, public_key, next_public_key FROM org_ca
WHERE org_id = @org_id
ORDER BY purpose
FOR SHARE;
