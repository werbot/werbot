-- name: DisabledMembers :one
-- One row, so a policy snapshot reads it in one round trip (ReadInOrg).
SELECT coalesce(array_agg(user_id ORDER BY user_id), '{}')::uuid[] FROM membership
WHERE org_id = @org_id AND disabled_at IS NOT NULL;
