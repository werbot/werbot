-- name: RevokeMemberGrants :many
-- Every live grant of a member ends now (deprovision).
UPDATE access_grant SET revoked_at = now()
WHERE org_id = @org_id AND user_id = @user_id AND revoked_at IS NULL AND expires_at > now()
RETURNING id, resource_id;

-- name: CancelMemberRequests :many
-- Every pending request of a member is canceled (deprovision).
UPDATE approval SET status = 'canceled', decided_at = now()
WHERE org_id = @org_id AND requester_user_id = @user_id AND status = 'pending'
RETURNING id;
