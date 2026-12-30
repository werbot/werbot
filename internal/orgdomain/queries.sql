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
UPDATE org_domain SET verified_at = coalesce(verified_at, now()), checked_at = now(), missing_since = NULL
WHERE id = @id AND org_id = @org_id
RETURNING *;

-- name: DeleteDomain :one
DELETE FROM org_domain WHERE id = @id AND org_id = @org_id RETURNING domain;

-- name: ListDue :many
-- The job (dbx.System): verified domains of every organization whose last
-- check is at least RecheckEvery old, never checked first, then the oldest.
-- Every lookup moves checked_at, so the next page starts from the top.
SELECT id, domain, token, checked_at FROM org_domain
WHERE verified_at IS NOT NULL AND (checked_at IS NULL OR checked_at <= @due::timestamptz)
ORDER BY checked_at NULLS FIRST, id LIMIT @page_size;

-- name: MarkFound :execrows
-- The job found the record. The writes of the job apply only to the row as
-- it was read (checked_at @read): a domain verified again, checked by another
-- run, unverified or deleted meanwhile keeps what that change wrote.
UPDATE org_domain SET checked_at = @now::timestamptz, missing_since = NULL
WHERE id = @id AND verified_at IS NOT NULL AND checked_at IS NOT DISTINCT FROM sqlc.narg(read)::timestamptz;

-- name: MarkMissing :one
-- The job found no record or got no answer: the row of misses starts now, and
-- once it is UnverifyAfter old (@cutoff) the verification ends. Same guard as
-- MarkFound. lost: the verification ended.
UPDATE org_domain SET checked_at = @now::timestamptz,
    verified_at = CASE WHEN missing_since <= @cutoff::timestamptz THEN NULL ELSE verified_at END,
    missing_since = CASE WHEN missing_since <= @cutoff::timestamptz THEN NULL ELSE coalesce(missing_since, @now::timestamptz) END
WHERE id = @id AND verified_at IS NOT NULL AND checked_at IS NOT DISTINCT FROM sqlc.narg(read)::timestamptz
RETURNING org_id, domain, (verified_at IS NULL)::boolean AS lost;
