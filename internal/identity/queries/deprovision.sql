-- name: DisableMembership :exec
UPDATE membership SET disabled_at = now(), disabled_reason = @reason::text
WHERE org_id = @org_id AND user_id = @user_id;

-- name: EnableMembership :execrows
UPDATE membership SET disabled_at = NULL, disabled_reason = NULL
WHERE org_id = @org_id AND user_id = @user_id AND disabled_at IS NOT NULL;
