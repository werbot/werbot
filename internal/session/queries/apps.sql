-- App login codes and app sessions of the https front (К1). Codes, tokens
-- and states are stored only as SHA-256; every TTL is checked against the
-- database clock.

-- name: AppResource :one
-- The type, subdomain (slug, else name) and pool of a resource of the
-- organization with the apps domain of its pool ('' without a pool or domain).
SELECT r.type, coalesce(nullif(r.config->>'slug', ''), r.name)::text AS subdomain, r.gateway_id,
       coalesce(g.apps_domain, '')::text AS apps_domain
FROM resource r
LEFT JOIN gateway g ON g.id = r.gateway_id AND g.org_id = r.org_id
WHERE r.id = @id AND r.org_id = @org_id;

-- name: InsertAppLoginCode :exec
-- A one-time login code of a browser session, valid for ttl_secs.
INSERT INTO app_login_code (code_hash, state_hash, org_id, user_id, resource_id, gateway_id, user_session_id, expires_at)
VALUES (@code_hash, @state_hash, @org_id, @user_id, @resource_id, @gateway_id, @user_session_id,
        now() + make_interval(secs => @ttl_secs::float8));

-- name: DeleteStaleAppLoginCodes :exec
-- Codes of the organization that expired over an hour ago.
DELETE FROM app_login_code WHERE org_id = @org_id AND expires_at < now() - interval '1 hour';

-- name: RedeemAppLoginCode :one
-- Spends the code once, only with its state for its resource and pool
-- before it and its browser session expire (a mismatch leaves it unspent),
-- and opens the app session of that browser session, until the resource's
-- max_duration (else max_secs) from now, never past the browser session.
WITH c AS (
    UPDATE app_login_code l SET used_at = now()
    WHERE l.code_hash = @code_hash AND l.state_hash = @state_hash AND l.org_id = @org_id
      AND l.resource_id = @resource_id AND l.gateway_id = @gateway_id
      AND l.used_at IS NULL AND l.expires_at > now()
      AND EXISTS (SELECT 1 FROM user_session u WHERE u.id = l.user_session_id AND u.expires_at > now())
    RETURNING l.org_id, l.user_id, l.resource_id, l.gateway_id, l.user_session_id
)
INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, expires_at)
SELECT c.org_id, c.user_id, c.resource_id, c.gateway_id, @token_hash, c.user_session_id,
       least(u.expires_at, now() + coalesce(r.max_duration, make_interval(secs => @max_secs::float8)))
FROM c JOIN resource r ON r.id = c.resource_id AND r.org_id = c.org_id
JOIN user_session u ON u.id = c.user_session_id
RETURNING *;

-- name: DeleteStaleAppSessions :exec
-- App sessions of the organization that expired over seven days ago.
DELETE FROM app_session WHERE org_id = @org_id AND expires_at < now() - interval '7 days';

-- name: InsertAppTokenSession :one
-- The app session of an access token of a live CLI session of the user, for
-- a resource of the pool, until the token expires or the resource's
-- max_duration (else max_secs) from now; no row when the token's hash
-- already has one or the resource is not in the pool.
INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, cli_session_id, agent_run_id, expires_at)
SELECT r.org_id, cs.user_id, r.id, r.gateway_id, @token_hash, cs.id, sqlc.narg(agent_run_id)::uuid,
       least(@expiry::timestamptz, now() + coalesce(r.max_duration, make_interval(secs => @max_secs::float8)))
FROM resource r
JOIN cli_session cs ON cs.id = @cli_session_id AND cs.org_id = r.org_id AND cs.user_id = @user_id AND cs.revoked_at IS NULL
WHERE r.id = @resource_id AND r.org_id = @org_id AND r.gateway_id = @gateway_id::uuid
ON CONFLICT (token_hash) DO NOTHING
RETURNING *;

-- name: AppTokenSession :one
-- The live app session of a token hash for the same user, CLI session,
-- resource and pool.
SELECT * FROM app_session
WHERE token_hash = @token_hash AND org_id = @org_id AND user_id = @user_id AND cli_session_id = @cli_session_id::uuid
  AND resource_id = @resource_id AND gateway_id = @gateway_id AND revoked_at IS NULL AND expires_at > now();

-- name: TouchAppSession :one
-- Marks the app session of a token hash in the pool seen, only while it is
-- live: not revoked, not expired, seen within idle_secs, its browser
-- session not expired or its CLI session not revoked.
UPDATE app_session a SET last_seen_at = now()
WHERE a.token_hash = @token_hash AND a.org_id = @org_id AND a.gateway_id = @gateway_id
  AND a.revoked_at IS NULL AND a.expires_at > now()
  AND a.last_seen_at > now() - make_interval(secs => @idle_secs::float8)
  AND (a.cli_session_id IS NULL OR EXISTS (
      SELECT 1 FROM cli_session c WHERE c.id = a.cli_session_id AND c.org_id = a.org_id AND c.revoked_at IS NULL))
  AND (a.user_session_id IS NULL OR EXISTS (
      SELECT 1 FROM user_session u WHERE u.id = a.user_session_id AND u.expires_at > now()))
RETURNING a.*;

-- name: RevokeSessionAppSession :one
-- Revokes the live app session of a session; no row without one.
UPDATE app_session a SET revoked_at = now()
FROM session s
WHERE s.id = @session_id AND s.org_id = @org_id AND a.id = s.app_session_id AND a.org_id = s.org_id
  AND a.revoked_at IS NULL
RETURNING a.id, a.resource_id;

-- name: RevokeAppSessionByToken :one
-- Revokes the app session of a token hash in the pool; no row when there is
-- none (unknown, another pool's or organization's, or already revoked).
UPDATE app_session SET revoked_at = now()
WHERE token_hash = @token_hash AND org_id = @org_id AND gateway_id = @gateway_id AND revoked_at IS NULL
RETURNING id, resource_id;

-- name: LiveAppSessionOf :one
-- Whether app session id is live (not revoked, not expired) for the user,
-- resource, pool and agent run (none for a person) of a session to start.
SELECT EXISTS (
    SELECT 1 FROM app_session
    WHERE id = @id AND org_id = @org_id AND user_id = @user_id AND resource_id = @resource_id AND gateway_id = @gateway_id
      AND agent_run_id IS NOT DISTINCT FROM sqlc.narg(agent_run_id)::uuid AND revoked_at IS NULL AND expires_at > now()
)::bool AS live;
