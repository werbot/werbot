-- App sessions of clients that cannot sign in with a browser: the server hands
-- the token out itself (OpenAppToken) and stores its SHA-256 only.

-- name: InsertIssuedAppSession :one
-- The app session of a new token for a resource, from the live browser or CLI
-- session of the user (one of the two): for max_secs, or the resource's
-- max_duration when that is shorter, never past that session. No row when the
-- session has ended or is another user's.
INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, cli_session_id, expires_at)
SELECT r.org_id, @user_id, r.id, r.gateway_id, @token_hash, u.id, c.id,
       least(u.expires_at, c.expires_at, c.absolute_expires_at,
             now() + least(r.max_duration, make_interval(secs => @max_secs::float8)))
FROM resource r
LEFT JOIN user_session u ON u.id = sqlc.narg(user_session_id)::uuid AND u.org_id = r.org_id AND u.user_id = @user_id
     AND u.expires_at > now()
LEFT JOIN cli_session c ON c.id = sqlc.narg(cli_session_id)::uuid AND c.org_id = r.org_id AND c.user_id = @user_id
     AND c.revoked_at IS NULL AND c.expires_at > now() AND c.absolute_expires_at > now()
WHERE r.id = @resource_id AND r.org_id = @org_id AND num_nonnulls(u.id, c.id) = 1
RETURNING *;
