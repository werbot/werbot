-- name: LockOrgDomains :exec
-- Adds of one organization run one at a time, so the limit check and the
-- insert see each other. Namespace WDOM of the two-key form.
SELECT pg_advisory_xact_lock(1464094541, hashtext(CAST(@org_id::uuid AS text)));

-- name: CountDomains :one
SELECT count(*) FROM org_domain WHERE org_id = @org_id;

-- name: ListDomains :many
SELECT * FROM org_domain WHERE org_id = @org_id ORDER BY domain;

-- name: GetDomain :one
SELECT * FROM org_domain WHERE id = @id AND org_id = @org_id;

-- name: AddDomain :one
INSERT INTO org_domain (org_id, domain, token) VALUES (@org_id, @domain, @token) RETURNING *;

-- name: MarkVerified :one
-- The DNS check passed. org_domain_verified_key refuses a domain another
-- organization holds verified.
UPDATE org_domain SET verified_at = coalesce(verified_at, now()), checked_at = now()
WHERE id = @id AND org_id = @org_id
RETURNING *;

-- name: DeleteDomain :one
DELETE FROM org_domain WHERE id = @id AND org_id = @org_id RETURNING domain;
