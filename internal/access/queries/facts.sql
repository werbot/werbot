-- name: ResourceLabels :many
-- The labels of the given resources of the organization.
SELECT r.id, coalesce(jsonb_object_agg(l.key, l.value) FILTER (WHERE l.key IS NOT NULL), '{}')::jsonb AS labels
FROM resource r
LEFT JOIN resource_label l ON l.resource_id = r.id AND l.org_id = r.org_id
WHERE r.org_id = @org_id AND r.id = ANY(@ids::uuid[])
GROUP BY r.id;

-- name: RecentDenials :one
-- The session.deny events of a user in the 24 hours before at (partial
-- index audit_event_session_deny_idx).
SELECT count(*)::int FROM audit_event
WHERE org_id = @org_id AND action = 'session.deny' AND actor_user_id = @actor_user_id
  AND created_at >= sqlc.arg(at)::timestamptz - interval '24 hours' AND created_at < sqlc.arg(at)::timestamptz;
