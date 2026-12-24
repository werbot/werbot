-- name: LockApproval :one
-- The approval locked for a vote, whether it is past its deadline or the
-- deadline of its step, and the time, all in database time. The membership of the
-- requester comes before the approval: the grant of the vote refers to it, and the end
-- of a membership takes the approvals along. Without it there is no row.
WITH requester AS MATERIALIZED (
    SELECT m.user_id FROM membership m JOIN approval a ON a.org_id = m.org_id AND a.requester_user_id = m.user_id
    WHERE a.id = @id AND a.org_id = @org_id FOR KEY SHARE OF m)
SELECT sqlc.embed(approval), approval.expires_at <= now() AS overdue,
    coalesce(approval.step_deadline <= now(), false)::bool AS step_overdue, now()::timestamptz AS now
FROM requester JOIN approval ON approval.requester_user_id = requester.user_id
WHERE approval.id = @id AND approval.org_id = @org_id
FOR UPDATE OF approval;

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
-- The approvers modules added to approval_ids who are enabled members, never
-- support.
SELECT a.approval_id, a.step, a.user_id
FROM approval_approver a
JOIN membership m ON m.org_id = a.org_id AND m.user_id = a.user_id AND m.disabled_at IS NULL
    AND m.support_request_id IS NULL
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

-- name: ApprovalOrg :one
-- The organization of approval id, only when it is the organization of the
-- transaction (none in a system transaction).
SELECT org_id FROM approval
WHERE id = @id AND org_id = nullif(current_setting('werbot.org_id', true), '')::uuid;

-- name: GetApprovalAnyOrg :one
-- An approval of any organization with its requester's login, its
-- resource's name and the latest end of its live grants (NULL: none).
SELECT sqlc.embed(a), u.login AS requester_login, coalesce(r.name, '')::text AS resource_name, live.expires_at AS grants_until
FROM approval a
JOIN users u ON u.id = a.requester_user_id
LEFT JOIN resource r ON r.id = a.resource_id AND r.org_id = a.org_id
LEFT JOIN access_grant live ON live.org_id = a.org_id AND live.id = (
    SELECT g.id FROM access_grant g
    WHERE g.org_id = a.org_id AND g.approval_id = a.id AND g.revoked_at IS NULL AND g.expires_at > now()
    ORDER BY g.expires_at DESC LIMIT 1)
WHERE a.id = @id;

-- name: SetApprovalDuration :execrows
-- A module limits the grant of the approval to end at until, which must be
-- in the future; the vote that follows checks the status. The membership of the
-- requester comes first, as in LockApproval.
WITH requester AS MATERIALIZED (
    SELECT m.user_id FROM membership m JOIN approval a ON a.org_id = m.org_id AND a.requester_user_id = m.user_id
    WHERE a.id = @id AND a.org_id = @org_id FOR KEY SHARE OF m)
UPDATE approval SET duration = least(duration, sqlc.arg(until)::timestamptz - now())
FROM requester
WHERE approval.id = @id AND approval.org_id = @org_id AND approval.requester_user_id = requester.user_id
    AND sqlc.arg(until)::timestamptz > now();

-- name: InsertApprovers :many
-- Adds the enabled members among user_ids, but the requester and support, to
-- the current step of the approval; returns those it added.
INSERT INTO approval_approver (approval_id, org_id, step, user_id, source)
SELECT a.id, a.org_id, a.step, m.user_id, @source
FROM approval a
JOIN membership m ON m.org_id = a.org_id AND m.disabled_at IS NULL AND m.support_request_id IS NULL
    AND m.user_id = ANY(@user_ids::uuid[]) AND m.user_id <> a.requester_user_id
WHERE a.id = @id AND a.org_id = @org_id
ON CONFLICT DO NOTHING
RETURNING user_id;

-- name: ResolveSubjects :many
-- The enabled members of the organization among user_ids or in team_ids,
-- ascending.
SELECT m.user_id FROM membership m
WHERE m.org_id = @org_id AND m.disabled_at IS NULL AND (m.user_id = ANY(@user_ids::uuid[]) OR EXISTS (
    SELECT 1 FROM team_member tm WHERE tm.org_id = m.org_id AND tm.user_id = m.user_id AND tm.team_id = ANY(@team_ids::uuid[])))
ORDER BY m.user_id;

-- name: SetPolicyRule :execrows
-- An empty rule removes it.
UPDATE approval_policy SET rule = nullif(@rule::text, '') WHERE id = @id AND org_id = @org_id;

-- name: GrantSettings :one
-- The grant limits of the organization, read in the caller's transaction.
SELECT extract(epoch FROM grant_default_ttl)::bigint AS grant_default_ttl_secs,
    extract(epoch FROM grant_max_ttl)::bigint AS grant_max_ttl_secs
FROM org_setting WHERE org_id = @org_id;
