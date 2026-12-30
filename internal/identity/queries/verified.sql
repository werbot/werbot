-- name: MarkEmailVerified :exec
-- Only while users.email is still the address that was proven.
UPDATE users SET email_verified_at = now() WHERE id = @id AND email = @email;

-- name: GetEmailProof :one
-- The user's email and whether the person proved it.
SELECT email, (email_verified_at IS NOT NULL)::bool AS proved FROM users WHERE id = @id;

-- name: UserByVerifiedEmail :one
-- users.email is unique, so at most one row matches.
SELECT u.id FROM users u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND m.disabled_at IS NULL AND (m.expires_at IS NULL OR m.expires_at > now())
    AND lower(u.email) = @email AND u.email_verified_at IS NOT NULL;
