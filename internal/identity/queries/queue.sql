-- name: QueueForChange :exec
-- Before LockOrgOwners: whoever changes a member stands alone in the queue (support_end_queue)
-- of the enabled owners and of the member, so no session start of theirs passes it. The nil UUID
-- comes first: the queue of the changes of the organization, in which no start stands. The order
-- is that of user_id alone: who is an owner can change while somebody waits. The member is
-- queued also when there is no such member yet.
SELECT pg_advisory_xact_lock(support_end_queue(@org_id::uuid, q.user_id)) FROM (
    SELECT user_id FROM membership WHERE org_id = @org_id AND role = 'owner' AND disabled_at IS NULL
    UNION SELECT @user_id::uuid
    UNION SELECT '00000000-0000-0000-0000-000000000000'::uuid
    ORDER BY user_id
) q;

-- name: QueueForDeletion :exec
-- Before LockUserForDeletion: the queue of the account, which has no organization. Only a
-- session start (shared), the deletion of the account and the purge of an organization of the
-- person (alone) stand in it, all before they lock the account.
SELECT pg_advisory_xact_lock(support_end_queue('00000000-0000-0000-0000-000000000000', @user_id::uuid));

-- name: QueueForMemberships :exec
-- QueueForChange in every organization of LockUserOrgOwners, by org_id, then user_id.
SELECT pg_advisory_xact_lock(support_end_queue(q.org_id, q.user_id)) FROM (
    SELECT m.org_id, m.user_id FROM membership m
    WHERE (m.user_id = @user_id OR (m.role = 'owner' AND m.disabled_at IS NULL))
      AND m.org_id IN (SELECT o.org_id FROM membership o WHERE o.user_id = @user_id AND o.support_request_id IS NULL)
    UNION SELECT o.org_id, '00000000-0000-0000-0000-000000000000'::uuid FROM membership o
    WHERE o.user_id = @user_id AND o.support_request_id IS NULL
    ORDER BY org_id, user_id
) q;
