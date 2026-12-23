-- name: AddSupportMember :execrows
-- No row: the user is a member already, also a disabled or expired one.
-- sessions_revoked_at: a session starts only for who signed in after this
-- (RecordSessionsRevoked in internal/session), so a connection that is left from an
-- earlier membership opens nothing.
INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id, sessions_revoked_at)
VALUES (@org_id, @user_id, @role, @expires_at, @support_request_id, clock_timestamp())
ON CONFLICT (org_id, user_id) DO NOTHING;

-- name: LockSupportMember :one
-- After LockUser: the membership is updated and deleted in one transaction, which
-- takes the user (lock order: ensureDeletable).
SELECT user_id FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @support_request_id FOR UPDATE;

-- name: DeleteSupportMember :exec
DELETE FROM membership WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @support_request_id;
