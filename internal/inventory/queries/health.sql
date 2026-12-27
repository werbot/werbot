-- name: UpsertResourceHealth :exec
-- Rows of resources outside the instance's pool or organization are skipped;
-- the newest of repeated resource ids wins. checked_at is clamped to now() and an
-- older result never replaces a newer one.
-- Each element of warnings is the newline-joined list of one result.
INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, error, checked_at, warnings, version)
SELECT DISTINCT ON (r.id) r.id, i.id, r.org_id, h.ok, h.error, least(h.checked_at, now()),
       string_to_array(h.warnings, E'\n'), h.version
FROM (SELECT unnest(@resource_ids::uuid[]) AS resource_id, unnest(@oks::bool[]) AS ok,
             unnest(@errors::text[]) AS error, unnest(@checked_ats::timestamptz[]) AS checked_at,
             unnest(@warnings::text[]) AS warnings, unnest(@versions::text[]) AS version) h
JOIN resource r ON r.id = h.resource_id AND r.org_id = @org_id
JOIN gateway_instance i ON i.id = @instance_id AND i.org_id = @org_id AND i.gateway_id = r.gateway_id
ORDER BY r.id, h.checked_at DESC
ON CONFLICT (resource_id, gateway_instance_id)
DO UPDATE SET ok = EXCLUDED.ok, error = EXCLUDED.error, checked_at = EXCLUDED.checked_at,
              warnings = EXCLUDED.warnings, version = EXCLUDED.version
WHERE resource_health.checked_at <= EXCLUDED.checked_at;

-- name: SetAgentReadonlyChecked :many
-- Check results of the agent_readonly credential from an instance of the
-- resource's pool. A result counts only for the current check version:
-- greatest(updated_at of the credential, resource.updated_at) in microseconds;
-- and only when it ended after the stored result of that version (the end
-- time is clamped to now()); of repeated ids the newest wins. changed is false
-- when status and detail stay. resource.updated_at stays: it is part of the
-- version.
UPDATE resource r
SET agent_readonly_status = h.status, agent_readonly_detail = h.detail, agent_readonly_checked_at = h.checked_at
FROM (SELECT DISTINCT ON (u.resource_id) u.resource_id, u.status, u.detail, u.version, least(u.checked_at, now()) AS checked_at
      FROM (SELECT unnest(@resource_ids::uuid[]) AS resource_id, unnest(@statuses::text[]) AS status,
                   unnest(@details::text[]) AS detail, unnest(@versions::bigint[]) AS version,
                   unnest(@checked_ats::timestamptz[]) AS checked_at) u
      ORDER BY u.resource_id, u.checked_at DESC) h,
     credential c, gateway_instance i, resource o
WHERE r.id = h.resource_id AND r.org_id = @org_id AND o.id = r.id
  AND c.resource_id = r.id AND c.org_id = r.org_id AND c.slot = 'agent_readonly'
  AND i.id = @instance_id AND i.org_id = @org_id AND i.gateway_id = r.gateway_id
  AND (extract(epoch FROM greatest(c.updated_at, r.updated_at)) * 1000000)::bigint = h.version
  AND (o.agent_readonly_checked_at IS NULL OR o.agent_readonly_checked_at < h.checked_at
       OR o.agent_readonly_checked_at < greatest(c.updated_at, r.updated_at))
RETURNING r.id, r.agent_readonly_status, r.agent_readonly_detail, h.checked_at::timestamptz AS checked_at,
  ((o.agent_readonly_status, o.agent_readonly_detail) IS DISTINCT FROM (h.status, h.detail))::bool AS changed;
