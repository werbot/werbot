-- name: ListMembers :many
-- Every enabled member of the organization with role, email, login and
-- teams: a disabled member neither approves nor gets mail, nor does one whose
-- access has expired. support marks a temporary member of support.
SELECT m.user_id, m.role, u.email, u.login, (m.support_request_id IS NOT NULL)::bool AS support,
    coalesce(array_agg(tm.team_id ORDER BY tm.team_id) FILTER (WHERE tm.team_id IS NOT NULL), '{}')::uuid[] AS team_ids
FROM membership m
JOIN users u ON u.id = m.user_id
LEFT JOIN team_member tm ON tm.org_id = m.org_id AND tm.user_id = m.user_id
WHERE m.org_id = @org_id AND m.disabled_at IS NULL AND (m.expires_at IS NULL OR m.expires_at > now())
GROUP BY m.org_id, m.user_id, u.id
ORDER BY m.user_id;

-- name: ListTargets :many
-- Every resource of the organization with its labels.
SELECT r.id, r.name,
    coalesce(jsonb_object_agg(l.key, l.value) FILTER (WHERE l.key IS NOT NULL), '{}')::jsonb AS labels
FROM resource r
LEFT JOIN resource_label l ON l.resource_id = r.id AND l.org_id = r.org_id
WHERE r.org_id = @org_id
GROUP BY r.id
ORDER BY r.id;

-- name: CreateApproval :one
-- The caller picks id and created_at (the policy context providers saw
-- them) and the risk, which no other query writes. A status other than
-- pending is decided now.
INSERT INTO approval (id, org_id, kind, requester_user_id, agent_run_id, resource_id, label_selector, duration,
    command, command_sha256, classes, reason, policy_id, break_glass, status, decided_at, expires_at, gateway_instance_id, ticket,
    created_at, risk)
VALUES (@id, @org_id, @kind, @requester_user_id, sqlc.narg(agent_run_id), sqlc.narg(resource_id), sqlc.narg(label_selector),
    make_interval(secs => sqlc.narg(duration_secs)::float8), sqlc.narg(command), sqlc.narg(command_sha256), sqlc.narg(classes),
    @reason, sqlc.narg(policy_id), @break_glass, @status::text, CASE WHEN @status::text = 'pending' THEN NULL ELSE now() END,
    sqlc.arg(created_at)::timestamptz + make_interval(secs => @expires_secs::float8), sqlc.narg(gateway_instance_id), sqlc.narg(ticket),
    sqlc.arg(created_at)::timestamptz, sqlc.narg(risk)::int)
RETURNING *;

-- name: GetApproval :one
SELECT * FROM approval WHERE id = @id AND org_id = @org_id;

-- name: DecideApproval :one
-- Only a pending approval before its deadline and its step deadline changes: one of concurrent decisions wins.
-- grant_secs (an approved access request) moves expires_at to the grant end, as CreateGrants computes it;
-- for an approved plan it is the plan's duration, never past the end of its agent run (none: now).
UPDATE approval SET status = @status, decided_by = @decided_by, decided_at = now(), comment = @comment,
    expires_at = CASE
        WHEN sqlc.narg(grant_secs)::float8 IS NULL THEN expires_at
        WHEN kind = 'plan' THEN LEAST(now() + make_interval(secs => sqlc.narg(grant_secs)::float8),
            COALESCE((SELECT r.expires_at FROM agent_run r WHERE r.id = approval.agent_run_id AND r.org_id = approval.org_id), now()))
        ELSE now() + make_interval(secs => sqlc.narg(grant_secs)::float8) END
WHERE approval.id = @id AND approval.org_id = @org_id AND approval.status = 'pending' AND approval.expires_at > now()
    AND (approval.step_deadline IS NULL OR approval.step_deadline > now())
RETURNING *;

-- name: GetApprovalState :one
SELECT status, (expires_at <= now() OR coalesce(step_deadline <= now(), false))::bool AS overdue FROM approval WHERE id = @id AND org_id = @org_id;

-- name: CancelApproval :one
-- An agent run (agent_run_id set) cancels only the requests of that run.
UPDATE approval SET status = 'canceled', decided_at = now()
WHERE id = @id AND org_id = @org_id AND requester_user_id = @requester_user_id AND kind = 'access' AND status = 'pending'
  AND (sqlc.narg(agent_run_id)::uuid IS NULL OR agent_run_id = sqlc.narg(agent_run_id)::uuid)
RETURNING id;

-- name: LockRequester :exec
-- The requester before the approval, which locks the membership: a break-glass
-- grant refers to the user too (created_by), and the deletion of an account
-- locks the user, then the membership.
SELECT id FROM users WHERE id = @id FOR KEY SHARE;

-- name: CreateGrants :many
-- One grant per resource; a break-glass grant needs a review.
INSERT INTO access_grant (org_id, approval_id, user_id, resource_id, expires_at, break_glass, needs_review, created_by)
SELECT @org_id::uuid, @approval_id::uuid, @user_id::uuid, r, now() + make_interval(secs => @duration_secs::float8),
    @break_glass::bool, @break_glass::bool, sqlc.narg(created_by)::uuid
FROM unnest(@resource_ids::uuid[]) AS r
RETURNING id, resource_id, expires_at;

-- name: NotifyApprovalDecided :exec
SELECT pg_notify('werbot_approval_decided', @payload::text);

-- name: ListApprovals :many
-- Newest first; a NULL row_limit lists every row.
SELECT sqlc.embed(a), u.login AS requester_login, coalesce(r.name, '')::text AS resource_name
FROM approval a
JOIN users u ON u.id = a.requester_user_id
LEFT JOIN resource r ON r.id = a.resource_id AND r.org_id = a.org_id
WHERE a.org_id = @org_id
  AND (sqlc.narg(id)::uuid IS NULL OR a.id = sqlc.narg(id)::uuid)
  AND (sqlc.narg(requester_user_id)::uuid IS NULL OR a.requester_user_id = sqlc.narg(requester_user_id)::uuid)
  AND (sqlc.narg(agent_run_id)::uuid IS NULL OR a.agent_run_id = sqlc.narg(agent_run_id)::uuid)
  AND (@status::text = '' OR a.status = @status::text)
ORDER BY a.created_at DESC, a.id DESC
LIMIT sqlc.narg(row_limit)::int OFFSET @row_offset::int;

-- name: DecidedCommands :many
-- Command decisions of one gateway instance after since, oldest first.
SELECT * FROM approval
WHERE org_id = @org_id AND kind = 'command' AND gateway_instance_id = @gateway_instance_id::uuid
  AND status IN ('approved', 'denied') AND decided_at > @since::timestamptz
ORDER BY decided_at, id;

-- name: LockCommand :exec
-- One call at a time looks for the approval of a command or opens it.
SELECT pg_advisory_xact_lock(hashtextextended(@lock_key::text, 0));

-- name: ReuseCommandApproval :one
-- The latest approval of the same command on the same resource by the same
-- requester and agent run (none: a person), pending within its deadline and
-- the deadline of its step, or approved within reuse_secs, moved to the
-- asking instance.
UPDATE approval a SET gateway_instance_id = @gateway_instance_id::uuid
WHERE a.org_id = @org_id::uuid AND a.id = (
    SELECT p.id FROM approval p
    WHERE p.org_id = @org_id::uuid AND p.kind = 'command' AND p.agent_run_id IS NOT DISTINCT FROM sqlc.narg(agent_run_id)::uuid
      AND p.requester_user_id = @requester_user_id::uuid AND p.resource_id = @resource_id::uuid
      AND p.command_sha256 = @command_sha256::bytea
      AND ((p.status = 'pending' AND p.expires_at > now() AND (p.step_deadline IS NULL OR p.step_deadline > now()))
        OR (p.status = 'approved' AND p.decided_at > now() - make_interval(secs => @reuse_secs::float8)))
    ORDER BY p.created_at DESC, p.id DESC
    LIMIT 1
    FOR UPDATE)
RETURNING *;

-- name: ResourceType :one
-- The type of a resource of the organization.
SELECT type FROM resource WHERE org_id = @org_id AND id = @id;

-- name: ExpireApprovals :many
-- Every organization: a pending approval past its deadline or the deadline of its step expires; one of concurrent runs wins each row.
WITH expired AS (
    UPDATE approval SET status = 'expired', decided_at = now()
    WHERE status = 'pending' AND (expires_at < now() OR step_deadline < now())
    RETURNING id, org_id, kind, step, requester_user_id, resource_id, label_selector
)
SELECT e.id, e.org_id, e.kind, e.step, e.label_selector, e.requester_user_id, u.email AS requester_email,
    coalesce(r.name, '')::text AS resource_name,
    EXISTS (SELECT 1 FROM organization o WHERE o.id = e.org_id AND o.state = 'blocked') AS org_blocked
FROM expired e
JOIN users u ON u.id = e.requester_user_id
LEFT JOIN resource r ON r.id = e.resource_id AND r.org_id = e.org_id
ORDER BY e.id;

-- name: SetApprovalExplanation :execrows
-- Only the first explanation of an approval is stored.
UPDATE approval SET explanation = @explanation
WHERE id = @id AND org_id = @org_id AND explanation IS NULL;
