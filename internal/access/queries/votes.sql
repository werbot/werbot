-- name: LockApproval :one
-- The approval locked for a vote, whether it is past its deadline or the
-- deadline of its step, and the time, all in database time.
SELECT sqlc.embed(approval), approval.expires_at <= now() AS overdue,
    coalesce(approval.step_deadline <= now(), false)::bool AS step_overdue, now()::timestamptz AS now
FROM approval WHERE id = @id AND org_id = @org_id
FOR UPDATE;

-- name: InsertVote :execrows
-- One vote per user and approval: a second one inserts nothing.
INSERT INTO approval_vote (approval_id, org_id, step, user_id, decision, comment, via)
VALUES (@approval_id, @org_id, @step, @user_id, @decision, @comment, @via)
ON CONFLICT DO NOTHING;

-- name: ListVotes :many
-- The votes of approval_ids in order; the login of a deleted user is "".
SELECT v.approval_id, v.user_id, coalesce(u.login, '')::text AS login, v.step, v.decision, v.via, v.comment, v.created_at
FROM approval_vote v
LEFT JOIN users u ON u.id = v.user_id
WHERE v.org_id = @org_id AND v.approval_id = ANY(@approval_ids::uuid[])
ORDER BY v.approval_id, v.created_at, v.user_id;

-- name: ListApproversOf :many
-- The approvers modules added to approval_ids who are enabled members.
SELECT a.approval_id, a.step, a.user_id
FROM approval_approver a
JOIN membership m ON m.org_id = a.org_id AND m.user_id = a.user_id AND m.disabled_at IS NULL
WHERE a.org_id = @org_id AND a.approval_id = ANY(@approval_ids::uuid[])
ORDER BY a.approval_id, a.step, a.user_id;

-- name: SetApprovalRule :exec
-- The module rule of a new approval, its snapshot and its first step.
UPDATE approval SET rule = @rule, rule_snapshot = @rule_snapshot, step = @step, step_deadline = sqlc.narg(step_deadline)
WHERE id = @id AND org_id = @org_id;

-- name: SetApprovalStep :exec
UPDATE approval SET step = @step, step_deadline = sqlc.narg(step_deadline)
WHERE id = @id AND org_id = @org_id AND status = 'pending';

-- name: ExpireApproval :one
-- A module rule found the approval past a step deadline.
UPDATE approval SET status = 'expired', decided_at = now()
WHERE id = @id AND org_id = @org_id AND status = 'pending'
RETURNING *;
