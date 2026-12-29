-- name: GetOrgLimit :many
-- No row: the organization has no limit of its own. Every query of this file
-- names org_id: the transaction may run as werbot_system.
SELECT value FROM org_limit WHERE org_id = @org_id AND "limit" = @limit_key;

-- name: ListOrgLimits :many
SELECT "limit", value FROM org_limit WHERE org_id = @org_id;

-- name: SetOrgLimit :execrows
INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES (@org_id, @limit_key, @value, @set_by)
ON CONFLICT (org_id, "limit") DO UPDATE SET value = excluded.value, set_by = excluded.set_by, updated_at = now();

-- name: DeleteOrgLimit :execrows
DELETE FROM org_limit WHERE org_id = @org_id AND "limit" = @limit_key;

-- name: ListLimitsOfOrgs :many
SELECT org_id, "limit", value FROM org_limit WHERE org_id = ANY(@org_ids::uuid[]);

-- name: LockLimit :exec
-- Until the transaction ends. A count that follows as a statement of its own
-- sees what the holder before committed (READ COMMITTED).
SELECT pg_advisory_xact_lock(hashtextextended(@lock_key::text, 0));

-- name: CountHumans :one
-- Who takes a place: the people active since first_day and the enabled
-- members who joined or were enabled again since, not a temporary member of
-- support. known: the subject is one of the active ones.
WITH active AS (
    SELECT DISTINCT d.subject_id FROM usage_daily d
    WHERE d.org_id = @org_id AND d.kind = 'human' AND d.day >= @first_day
), placed AS (
    SELECT subject_id FROM active
    UNION
    SELECT n.user_id FROM membership n WHERE n.org_id = @org_id AND n.disabled_at IS NULL AND (n.created_at >= @since OR n.enabled_at >= @since)
      AND n.support_request_id IS NULL
)
SELECT (SELECT count(*) FROM placed) AS used,
    EXISTS (SELECT 1 FROM active WHERE active.subject_id = @subject::uuid) AS known;

-- name: CountAgents :one
-- As CountHumans; a new agent takes a place while it is not frozen.
WITH active AS (
    SELECT DISTINCT d.subject_id FROM usage_daily d
    WHERE d.org_id = @org_id AND d.kind = 'agent' AND d.day >= @first_day
), placed AS (
    SELECT subject_id FROM active
    UNION
    SELECT n.id FROM agent n WHERE n.org_id = @org_id AND n.status = 'active' AND n.created_at >= @since
)
SELECT (SELECT count(*) FROM placed) AS used,
    EXISTS (SELECT 1 FROM active WHERE active.subject_id = @subject::uuid) AS known;

-- name: CountPools :one
-- The pool local takes a place too: its name is not reserved.
SELECT count(*) FROM gateway WHERE org_id = @org_id;

-- name: CountRelaySessions :one
SELECT count(*) FROM session WHERE org_id = @org_id AND transport = 'relay' AND ended_at IS NULL;

-- name: CountChildren :one
-- Every child counts, also a suspended one and one that waits for its deletion or is being
-- purged: else deleting children would make room for more. Only werbot_system sees them.
SELECT count(*) FROM organization WHERE parent_id = @org_id::uuid;
