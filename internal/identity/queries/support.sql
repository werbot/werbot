-- name: AddSupportMember :execrows
-- No row: the user is a member already, also a disabled or expired one.
-- sessions_revoked_at: a session starts only for who signed in after this
-- (RecordSignOut), so a connection that is left from an
-- earlier membership opens nothing.
INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id, sessions_revoked_at)
VALUES (@org_id, @user_id, @role, @expires_at, @support_request_id, clock_timestamp())
ON CONFLICT (org_id, user_id) DO NOTHING;

-- name: LockSupportMember :one
-- After LockUser: the membership is updated and deleted in one transaction, which
-- takes the user (lock order: ensureDeletable).
SELECT user_id FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @support_request_id FOR UPDATE;

-- name: QueueForSupportEnd :execrows
-- Directly before a lock of the temporary membership of the person in the organization,
-- and a statement of its own: no session start of the person passes it
-- (support_end_queue). For anybody else it locks nothing.
SELECT pg_advisory_xact_lock(support_end_queue(org_id, user_id)) FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id IS NOT NULL;

-- name: LockTemporaryRole :one
-- LockMemberRole of a temporary member, after QueueForSupportEnd. It can be disabled and
-- signed out, not removed or changed: NO KEY, so what refers to the membership goes on
-- and does not hold it up.
SELECT role, (disabled_at IS NOT NULL)::bool AS disabled, true AS support FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id IS NOT NULL FOR NO KEY UPDATE;

-- name: ShareOwnMemberships :exec
-- The regular memberships of the user, before EndSupportAccess: whoever disables or signs
-- out the user there has the sign-ins and then waits for the accesses at the commit.
SELECT org_id FROM membership WHERE user_id = @user_id AND support_request_id IS NULL ORDER BY org_id FOR SHARE;

-- name: EndSupportAccess :exec
-- What support_access_over does, for a person who is signed out of every organization
-- without a change of a regular membership.
SELECT support_end_all(@user_id, 'requester_signed_out');

-- name: DeleteSupportMember :exec
DELETE FROM membership WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @support_request_id;
