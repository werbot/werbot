-- name: EmailInUse :one
-- Whether any user has the normalized email; only werbot_system sees every user.
SELECT EXISTS (SELECT 1 FROM users WHERE lower(email) = @email);

-- name: SetUserEmail :exec
-- The new email of a followed change link: its user proved the mailbox.
UPDATE users SET email = @email, email_verified_at = now(), updated_at = now() WHERE id = @id;

-- name: GetPendingEmail :one
-- The new email of the user's live change link asked for in org_id, if any (a
-- new request voids the older). The filter holds under werbot_system too.
SELECT email::text FROM one_time_token
WHERE user_id = @user_id::uuid AND org_id = @org_id::uuid AND kind = 'email_change' AND used_at IS NULL AND expires_at > now()
ORDER BY created_at DESC LIMIT 1;
