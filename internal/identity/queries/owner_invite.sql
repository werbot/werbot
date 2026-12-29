-- name: HasMembers :one
-- Whether the organization has a membership of any kind, also a disabled one.
SELECT EXISTS (SELECT 1 FROM membership WHERE org_id = @org_id)::bool AS has;

-- name: DeleteOwnerInvites :exec
-- Fails with lock_not_available while a link is being accepted: that transaction has the
-- token and waits for the organization, which the caller has.
WITH open AS (
    SELECT token_hash FROM one_time_token
    WHERE org_id = @org_id::uuid AND kind = 'invite' AND role = 'owner' AND used_at IS NULL
    FOR UPDATE NOWAIT)
DELETE FROM one_time_token t USING open WHERE t.token_hash = open.token_hash;
