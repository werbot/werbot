-- name: CreateOneTimeToken :exec
INSERT INTO one_time_token (token_hash, kind, org_id, user_id, email, role, login_method, idp_id, expires_at)
VALUES (@token_hash, @kind, @org_id, @user_id, @email, @role, sqlc.narg('login_method'), sqlc.narg('idp_id'),
    now() + make_interval(secs => @ttl_seconds::float8));

-- name: GetTokenUser :one
-- The user of a live token (NULL for an invitation), without spending it.
SELECT user_id FROM one_time_token
WHERE token_hash = @token_hash AND kind = @kind AND used_at IS NULL AND expires_at > now();

-- name: GetTokenOrg :one
-- The organization of a live token, without spending it.
SELECT org_id FROM one_time_token
WHERE token_hash = @token_hash AND kind = @kind AND used_at IS NULL AND expires_at > now();

-- name: ConsumeOneTimeToken :one
UPDATE one_time_token SET used_at = now()
WHERE token_hash = @token_hash AND kind = @kind AND used_at IS NULL AND expires_at > now()
RETURNING org_id, user_id, email, role;

-- name: VoidUserTokens :exec
-- With org_id only those of that organization.
UPDATE one_time_token SET used_at = now()
WHERE user_id = @user_id::uuid AND kind = @kind AND used_at IS NULL AND (sqlc.narg(org_id)::uuid IS NULL OR org_id = sqlc.narg(org_id));

-- name: ListInvites :many
SELECT email::text, role::text, expires_at FROM one_time_token
WHERE org_id = @org_id::uuid AND kind = 'invite' AND used_at IS NULL AND expires_at > now()
ORDER BY created_at;
