-- name: VersionNoticeInstances :many
-- The organization's instances seen within the window, with their pool names.
SELECT g.name AS pool, i.hostname, i.version
FROM gateway_instance i
JOIN gateway g ON g.id = i.gateway_id AND g.org_id = i.org_id
WHERE i.org_id = @org_id AND i.last_seen_at > now() - make_interval(secs => @window_seconds::float8)
ORDER BY g.name, i.hostname, i.id;

-- name: VersionNoticeSent :one
-- The audit event is the memory of a letter: one inside the window means it went already.
SELECT EXISTS (
    SELECT 1 FROM audit_event
    WHERE org_id = @org_id AND action = 'gateway.version_notice'
      AND created_at > now() - make_interval(secs => @window_seconds::float8)
)::bool AS sent;

-- name: OrgOwnerEmails :many
SELECT DISTINCT u.email, o.name AS org_name
FROM membership m
JOIN users u ON u.id = m.user_id
JOIN organization o ON o.id = m.org_id
WHERE m.org_id = @org_id AND m.role = 'owner' AND m.disabled_at IS NULL
ORDER BY u.email;

-- name: OrgsWithRecentInstances :many
-- A page of organizations after the given id that have an instance seen within
-- the window, with the versions of those instances; one that is not active gets
-- no letter. Read by the fan-out in a system transaction, over every organization.
SELECT org_id, array_agg(DISTINCT version)::text[] AS versions
FROM gateway_instance
WHERE org_id > @after AND EXISTS (SELECT 1 FROM organization o WHERE o.id = org_id AND o.state = 'active')
  AND last_seen_at > now() - make_interval(secs => @window_seconds::float8)
GROUP BY org_id
ORDER BY org_id
LIMIT @page;
