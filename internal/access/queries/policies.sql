-- name: ListApprovalPolicies :many
SELECT id, org_id, name, resource_selector, requesters, approvers, mode,
    extract(epoch FROM max_duration)::bigint AS max_duration_secs,
    require_reason, four_eyes, break_glass, created_by, created_at, rule, chat_approve, auto_condition
FROM approval_policy WHERE org_id = @org_id ORDER BY name;

-- name: CreateApprovalPolicy :one
INSERT INTO approval_policy (org_id, name, resource_selector, requesters, approvers, mode, max_duration,
    require_reason, four_eyes, break_glass, created_by, chat_approve, auto_condition)
VALUES (@org_id, @name, @resource_selector, @requesters, @approvers, @mode, make_interval(secs => @max_duration_secs::float8),
    @require_reason, @four_eyes, @break_glass, @created_by, @chat_approve, nullif(sqlc.narg(auto_condition)::text, ''))
RETURNING id, org_id, name, resource_selector, requesters, approvers, mode,
    extract(epoch FROM max_duration)::bigint AS max_duration_secs,
    require_reason, four_eyes, break_glass, created_by, created_at, rule, chat_approve, auto_condition;

-- name: UpdateApprovalPolicy :one
UPDATE approval_policy SET name = @name, resource_selector = @resource_selector, requesters = @requesters,
    approvers = @approvers, mode = @mode, max_duration = make_interval(secs => @max_duration_secs::float8),
    require_reason = @require_reason, four_eyes = @four_eyes, break_glass = @break_glass, chat_approve = @chat_approve,
    -- NULL keeps the condition, '' removes it.
    auto_condition = CASE WHEN sqlc.narg(auto_condition)::text IS NULL THEN auto_condition
                          ELSE nullif(sqlc.narg(auto_condition)::text, '') END
WHERE id = @id AND org_id = @org_id
RETURNING id, org_id, name, resource_selector, requesters, approvers, mode,
    extract(epoch FROM max_duration)::bigint AS max_duration_secs,
    require_reason, four_eyes, break_glass, created_by, created_at, rule, chat_approve, auto_condition;

-- name: DeleteApprovalPolicy :one
DELETE FROM approval_policy WHERE id = @id AND org_id = @org_id
RETURNING name, mode, break_glass;

-- name: CountPolicyRefs :one
-- How many of the given ids exist in the organization, one count per kind.
SELECT (SELECT count(*) FROM resource r WHERE r.org_id = @org_id AND r.id = ANY(@resource_ids::uuid[]))::int AS resources,
       (SELECT count(*) FROM membership m WHERE m.org_id = @org_id AND m.user_id = ANY(@user_ids::uuid[])
           AND (m.expires_at IS NULL OR m.expires_at > now()))::int AS users,
       (SELECT count(*) FROM team t WHERE t.org_id = @org_id AND t.id = ANY(@team_ids::uuid[]))::int AS teams;
