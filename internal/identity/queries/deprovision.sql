-- name: DisableMembership :exec
-- Its sessions end with it: RecordSessionsRevoked in internal/session leaves a
-- disabled membership to this one update, because a second update of the row in one
-- transaction locks the user, who comes before the membership (ensureDeletable).
UPDATE membership SET disabled_at = now(), disabled_reason = @reason::text, sessions_revoked_at = clock_timestamp()
WHERE org_id = @org_id AND user_id = @user_id;

-- name: EnableMembership :execrows
UPDATE membership SET disabled_at = NULL, disabled_reason = NULL
WHERE org_id = @org_id AND user_id = @user_id AND disabled_at IS NOT NULL;
