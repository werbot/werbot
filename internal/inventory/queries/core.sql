-- name: CreateResource :one
INSERT INTO resource (org_id, name, type, category, gateway_id, config, preset_id, idle_timeout, max_duration)
VALUES (@org_id, @name, @type, @category, @gateway_id, @config, @preset_id,
        make_interval(secs => sqlc.narg(idle_secs)::bigint), make_interval(secs => sqlc.narg(max_secs)::bigint))
RETURNING id;

-- name: UpdateResource :execrows
UPDATE resource
SET name = @name, gateway_id = @gateway_id, config = coalesce(sqlc.narg(config)::jsonb, config),
    idle_timeout = make_interval(secs => sqlc.narg(idle_secs)::bigint),
    max_duration = make_interval(secs => sqlc.narg(max_secs)::bigint), updated_at = now(),
    -- A configuration change invalidates the check of the agent_readonly credential.
    agent_readonly_status = CASE WHEN agent_readonly_status = 'none' THEN 'none' ELSE 'pending' END,
    agent_readonly_detail = CASE WHEN agent_readonly_status = 'none' THEN agent_readonly_detail ELSE '' END
WHERE id = @id AND org_id = @org_id;

-- name: DeleteResource :execrows
DELETE FROM resource WHERE id = @id AND org_id = @org_id;

-- name: GetResource :one
-- idle_secs and max_secs are 0 when unset (the valid minimum is 60);
-- health_checked_at is the epoch while the health is unknown.
SELECT r.id, r.org_id, r.name, r.type, r.category, r.gateway_id, r.config, r.preset_id, r.created_at, r.updated_at,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l WHERE l.resource_id = r.id), '{}')::jsonb AS labels,
       h.key_type, h.public_key, h.fingerprint_sha256, h.created_at AS host_key_created_at,
       coalesce(extract(epoch FROM r.idle_timeout), 0)::bigint AS idle_secs,
       coalesce(extract(epoch FROM r.max_duration), 0)::bigint AS max_secs,
       CASE WHEN hs.n = 0 THEN 'unknown' WHEN hs.any_ok THEN 'healthy' ELSE 'unhealthy' END::text AS health_state,
       coalesce(hs.checked_at, 'epoch'::timestamptz)::timestamptz AS health_checked_at,
       coalesce(hs.last_error, '')::text AS health_error,
       r.agent_readonly_status, r.agent_readonly_detail
FROM resource r
LEFT JOIN resource_host_key h ON h.resource_id = r.id
-- Fresh (3 min) probes of the online instances of the resource's pool.
LEFT JOIN LATERAL (
    SELECT count(*) AS n, coalesce(bool_or(rh.ok), false) AS any_ok, max(rh.checked_at) AS checked_at,
           (array_agg(rh.error ORDER BY rh.checked_at DESC) FILTER (WHERE NOT rh.ok))[1] AS last_error
    FROM resource_health rh
    JOIN gateway_instance gi ON gi.id = rh.gateway_instance_id AND gi.org_id = r.org_id AND gi.gateway_id = r.gateway_id
    WHERE rh.resource_id = r.id AND rh.org_id = r.org_id
      AND gi.last_seen_at > now() - interval '45 seconds'
      AND rh.checked_at > now() - interval '3 minutes'
) hs ON true
WHERE r.id = @id AND r.org_id = @org_id;

-- name: ListResources :many
-- An empty label_filter matches everything; a NULL gateway_id means any gateway.
SELECT r.id, r.org_id, r.name, r.type, r.category, r.gateway_id, r.config, r.preset_id, r.created_at, r.updated_at,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l WHERE l.resource_id = r.id), '{}')::jsonb AS labels,
       h.key_type, h.public_key, h.fingerprint_sha256, h.created_at AS host_key_created_at,
       coalesce(extract(epoch FROM r.idle_timeout), 0)::bigint AS idle_secs,
       coalesce(extract(epoch FROM r.max_duration), 0)::bigint AS max_secs,
       CASE WHEN hs.n = 0 THEN 'unknown' WHEN hs.any_ok THEN 'healthy' ELSE 'unhealthy' END::text AS health_state,
       coalesce(hs.checked_at, 'epoch'::timestamptz)::timestamptz AS health_checked_at,
       coalesce(hs.last_error, '')::text AS health_error,
       r.agent_readonly_status, r.agent_readonly_detail
FROM resource r
LEFT JOIN resource_host_key h ON h.resource_id = r.id
-- Fresh (3 min) probes of the online instances of the resource's pool.
LEFT JOIN LATERAL (
    SELECT count(*) AS n, coalesce(bool_or(rh.ok), false) AS any_ok, max(rh.checked_at) AS checked_at,
           (array_agg(rh.error ORDER BY rh.checked_at DESC) FILTER (WHERE NOT rh.ok))[1] AS last_error
    FROM resource_health rh
    JOIN gateway_instance gi ON gi.id = rh.gateway_instance_id AND gi.org_id = r.org_id AND gi.gateway_id = r.gateway_id
    WHERE rh.resource_id = r.id AND rh.org_id = r.org_id
      AND gi.last_seen_at > now() - interval '45 seconds'
      AND rh.checked_at > now() - interval '3 minutes'
) hs ON true
WHERE r.org_id = @org_id
  AND (sqlc.narg(gateway_id)::uuid IS NULL OR r.gateway_id = sqlc.narg(gateway_id)::uuid)
  AND NOT EXISTS (
      SELECT 1 FROM jsonb_each_text(@label_filter::jsonb) f
      WHERE NOT EXISTS (
          SELECT 1 FROM resource_label l
          WHERE l.resource_id = r.id AND l.key = f.key AND l.value = f.value))
ORDER BY r.name;

-- name: ResourceTypeOwnedBy :one
-- The resource filter of ListResources for one pool without labels, by id;
-- no row when the pool does not serve the resource.
SELECT type FROM resource WHERE id = @id AND org_id = @org_id AND gateway_id = @gateway_id;

-- name: DeleteLabels :exec
DELETE FROM resource_label WHERE resource_id = @resource_id AND org_id = @org_id;

-- name: InsertLabels :exec
INSERT INTO resource_label (resource_id, org_id, key, value)
SELECT @resource_id::uuid, @org_id::uuid, key, value FROM jsonb_each_text(@labels::jsonb);

-- name: InsertHostKey :execrows
INSERT INTO resource_host_key (resource_id, org_id, key_type, public_key, fingerprint_sha256)
VALUES (@resource_id, @org_id, @key_type, @public_key, @fingerprint_sha256)
ON CONFLICT (resource_id) DO NOTHING;

-- name: GetHostKeyFingerprint :one
SELECT fingerprint_sha256 FROM resource_host_key WHERE resource_id = @resource_id AND org_id = @org_id;

-- name: DeleteHostKey :execrows
DELETE FROM resource_host_key WHERE resource_id = @resource_id AND org_id = @org_id;

-- name: NotifyHostKeyChanged :exec
-- resource_host_key has no org_changed trigger; the pool snapshot carries the pin.
SELECT pg_notify('werbot_org_changed', CAST(@org_id::uuid AS text));

-- name: OrgGatewayIDs :many
-- Two rows are enough to tell "none", "the only one" and "several".
SELECT id FROM gateway WHERE org_id = @org_id ORDER BY created_at, id LIMIT 2;

-- name: LockOrgPools :exec
-- Held from the creation of the first pool to commit, so a resource saved
-- meanwhile either sees the pool or is assigned to it. The two-key form
-- (namespace WERB) never collides with the bigint keys of db.BootstrapLock.
SELECT pg_advisory_xact_lock(1464160834, hashtext(CAST(@org_id::uuid AS text)));

-- name: LockOrgPoolsShared :exec
SELECT pg_advisory_xact_lock_shared(1464160834, hashtext(CAST(@org_id::uuid AS text)));

-- name: CreateGateway :one
INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
VALUES (@org_id, @name, @host_key_ciphertext, @host_key_key_id)
RETURNING id, created_at, relay;

-- name: CreateGatewayIfAbsent :one
-- No row when the pool already exists.
INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
VALUES (@org_id, @name, @host_key_ciphertext, @host_key_key_id)
ON CONFLICT (org_id, name) DO NOTHING
RETURNING id;

-- name: GetGatewayIDByName :one
SELECT id FROM gateway WHERE org_id = @org_id AND name = @name;

-- name: AssignUnpooledResources :execrows
-- Only while gateway_id is the single pool of the organization.
UPDATE resource r SET gateway_id = @gateway_id::uuid, updated_at = now()
WHERE r.org_id = @org_id AND r.gateway_id IS NULL
  AND (SELECT count(*) FROM gateway g WHERE g.org_id = @org_id) = 1;

-- name: ListGateways :many
SELECT id, org_id, name, created_at, ssh_address, ws_url, relay, host_key_ciphertext, host_key_key_id
FROM gateway WHERE org_id = @org_id ORDER BY name;

-- name: UpdateGateway :execrows
-- A null relay keeps the column.
UPDATE gateway SET ssh_address = @ssh_address, ws_url = @ws_url, relay = coalesce(sqlc.narg('relay')::boolean, relay)
WHERE id = @id AND org_id = @org_id;

-- name: GatewayServesResources :one
SELECT EXISTS (SELECT 1 FROM resource WHERE gateway_id = @id AND org_id = @org_id);

-- name: DeleteGateway :execrows
DELETE FROM gateway WHERE id = @id AND org_id = @org_id;

-- name: ListInstances :many
SELECT id, gateway_id, org_id, hostname, version, cert_serial, connectors, client_ip,
       cert_expires_at, created_at, last_seen_at,
       coalesce(last_seen_at > now() - interval '45 seconds', false)::bool AS online, modules
FROM gateway_instance
WHERE org_id = @org_id
ORDER BY created_at, id;

-- name: CountInstanceSessions :many
-- How many sessions each instance runs, those included that the server gave up as lost.
SELECT i.id, ((SELECT count(*) FROM session s WHERE s.gateway_instance_id = i.id AND s.org_id = i.org_id AND s.ended_at IS NULL)
    + (SELECT count(*) FROM session l WHERE l.gateway_instance_id = i.id AND l.org_id = i.org_id AND l.lost_at IS NOT NULL))::int AS sessions
FROM gateway_instance i
WHERE i.org_id = @org_id;

-- name: AuthenticateInstance :one
-- The instance id comes from a verified certificate: no org filter. The previous
-- serial matches until the current one is first used; that use clears it.
WITH first_use AS (
    UPDATE gateway_instance u SET prev_cert_serial = NULL
    WHERE u.id = @id AND u.gateway_id = @gateway_id AND u.cert_serial = @cert_serial AND u.prev_cert_serial IS NOT NULL
)
SELECT i.id, i.gateway_id, i.org_id, i.hostname, i.version, i.cert_serial, i.connectors, i.client_ip,
       i.cert_expires_at, i.created_at, i.last_seen_at,
       coalesce(i.last_seen_at > now() - interval '45 seconds', false)::bool AS online, i.modules
FROM gateway_instance i
WHERE i.id = @id AND i.gateway_id = @gateway_id AND @cert_serial IN (i.cert_serial, i.prev_cert_serial);

-- name: InstanceExists :one
-- Also true when the row of the installation is missing: a database that is empty, or that
-- a restore fills at the moment, says nothing about an instance.
SELECT (EXISTS (SELECT 1 FROM gateway_instance i WHERE i.id = @id) OR NOT EXISTS (SELECT 1 FROM installation))::bool AS found;

-- name: GetGatewayMinVersion :one
SELECT gateway_min_version FROM installation;

-- name: CreateInstance :exec
INSERT INTO gateway_instance (id, gateway_id, org_id, hostname, cert_serial, cert_expires_at, version, connectors, client_ip)
VALUES (@id, @gateway_id, @org_id, @hostname, @cert_serial, @cert_expires_at, @version, @connectors, @client_ip);

-- name: GetInstanceGatewayID :one
SELECT gateway_id FROM gateway_instance WHERE id = @id FOR UPDATE;

-- name: RenewInstanceCert :exec
-- A set prev_cert_serial means the current serial was never used: the instance
-- still holds the previous one, so it stays valid.
UPDATE gateway_instance
SET prev_cert_serial = coalesce(prev_cert_serial, cert_serial), cert_serial = @cert_serial, cert_expires_at = @cert_expires_at
WHERE id = @id;

-- name: HeartbeatInstance :execrows
UPDATE gateway_instance SET last_seen_at = now(), version = @version, connectors = @connectors, modules = @modules WHERE id = @id;

-- name: InstanceModules :one
-- The modules the instance runs, as its last heartbeat sent them.
SELECT modules FROM gateway_instance WHERE id = @id AND org_id = @org_id;

-- name: MarkRemoving :many
-- Closes one instance, or all of a pool, for new sessions. FOR UPDATE waits for the
-- sessions that are starting on them: the statements after this one see those.
UPDATE gateway_instance SET removing_at = now()
WHERE id IN (
    SELECT i.id FROM gateway_instance i
    WHERE i.org_id = @org_id AND (i.id = sqlc.narg(instance_id)::uuid OR i.gateway_id = sqlc.narg(gateway_id)::uuid)
    ORDER BY i.id FOR UPDATE)
RETURNING id, removing_at::timestamptz AS removing_at;

-- name: ClearRemoving :exec
-- Leaves the mark of another removal of the same instance.
UPDATE gateway_instance SET removing_at = NULL
WHERE org_id = @org_id AND id = ANY(@ids::uuid[]) AND removing_at = @removing_at::timestamptz;

-- name: DeleteInstance :one
DELETE FROM gateway_instance WHERE id = @id AND org_id = @org_id RETURNING gateway_id;

-- name: ClearEndedSessions :execrows
-- The deletion of an instance clears it in all its sessions in one statement, and a
-- million take 12 s. This takes a portion of them before. The instance can stay after all,
-- so a session keeps it for as long as its gateway may send something: while it runs or is
-- lost, for an hour after its end, and until its real end and its recording are there.
-- keep are those that the removal still waits for: some have no row of a recording yet.
UPDATE session SET gateway_instance_id = NULL
WHERE ctid = ANY(ARRAY(
    SELECT s.ctid FROM session s
    WHERE s.gateway_instance_id = ANY(@instance_ids::uuid[]) AND s.ended_at < now() - interval '1 hour'
      AND s.end_reason <> 'gateway_lost'
      AND NOT EXISTS (SELECT 1 FROM recording r WHERE r.session_id = s.id AND r.verified_at IS NULL)
      AND s.id NOT IN (SELECT unnest(@keep::uuid[]))
    LIMIT @portion::int FOR NO KEY UPDATE SKIP LOCKED));

-- name: ExpiredInstances :many
SELECT id FROM gateway_instance WHERE cert_expires_at < now() - interval '24 hours';

-- name: DeleteExpiredInstances :execrows
DELETE FROM gateway_instance WHERE cert_expires_at < now() - interval '24 hours';

-- name: CreateJoinToken :one
INSERT INTO gateway_join_token (token_hash, org_id, gateway_id, max_uses, expires_at, created_by)
VALUES (@token_hash, @org_id, @gateway_id, @max_uses, now() + make_interval(secs => @ttl_seconds::float8), @created_by)
RETURNING id, expires_at;

-- name: ListJoinTokens :many
SELECT id, max_uses, uses, expires_at, revoked_at, created_by, created_at
FROM gateway_join_token
WHERE gateway_id = @gateway_id AND org_id = @org_id
ORDER BY created_at, id;

-- name: RevokeJoinToken :one
-- revoked_now: this transaction set revoked_at (an earlier revoke has an earlier time).
UPDATE gateway_join_token SET revoked_at = coalesce(revoked_at, now())
WHERE id = @id AND org_id = @org_id
RETURNING gateway_id, (revoked_at = now())::bool AS revoked_now;

-- name: GetJoinTokenHostKey :one
-- The host key of the pool of a token that can be spent; SpendJoinToken decides.
SELECT g.id AS gateway_id, g.org_id, g.host_key_ciphertext, g.host_key_key_id
FROM gateway_join_token t
JOIN gateway g ON g.id = t.gateway_id AND g.org_id = t.org_id
WHERE t.token_hash = @token_hash AND t.uses < t.max_uses AND t.expires_at > now() AND t.revoked_at IS NULL;

-- name: SpendJoinToken :one
UPDATE gateway_join_token SET uses = uses + 1
WHERE token_hash = @token_hash AND uses < max_uses AND expires_at > now() AND revoked_at IS NULL
RETURNING id, org_id, gateway_id;

-- name: DeleteExpiredJoinTokens :execrows
DELETE FROM gateway_join_token WHERE expires_at < now() - interval '7 days';

-- name: UpsertResourceHealth :exec
-- Rows of resources outside the instance's pool or organization are skipped;
-- the newest of repeated resource ids wins. checked_at is clamped to now() and an
-- older result never replaces a newer one.
INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, error, checked_at)
SELECT DISTINCT ON (r.id) r.id, i.id, r.org_id, h.ok, h.error, least(h.checked_at, now())
FROM (SELECT unnest(@resource_ids::uuid[]) AS resource_id, unnest(@oks::bool[]) AS ok,
             unnest(@errors::text[]) AS error, unnest(@checked_ats::timestamptz[]) AS checked_at) h
JOIN resource r ON r.id = h.resource_id AND r.org_id = @org_id
JOIN gateway_instance i ON i.id = @instance_id AND i.org_id = @org_id AND i.gateway_id = r.gateway_id
ORDER BY r.id, h.checked_at DESC
ON CONFLICT (resource_id, gateway_instance_id)
DO UPDATE SET ok = EXCLUDED.ok, error = EXCLUDED.error, checked_at = EXCLUDED.checked_at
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

-- name: OnlineInstanceIDs :many
SELECT id FROM gateway_instance
WHERE gateway_id = @gateway_id AND last_seen_at > now() - interval '45 seconds'
ORDER BY id;

-- name: ListResourcePresets :many
SELECT id, org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by, created_at
FROM resource_preset WHERE org_id = @org_id ORDER BY name;

-- name: GetResourcePreset :one
SELECT id, org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by, created_at
FROM resource_preset WHERE id = @id AND org_id = @org_id;

-- name: CreateResourcePreset :one
INSERT INTO resource_preset (org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by)
VALUES (@org_id, @name, @base_type, @display_name, @icon, @default_ports, @category, @launch_hint, @created_by)
RETURNING id, org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by, created_at;

-- name: UpdateResourcePreset :one
UPDATE resource_preset
SET display_name = @display_name, icon = @icon, default_ports = @default_ports, category = @category, launch_hint = @launch_hint
WHERE id = @id AND org_id = @org_id
RETURNING id, org_id, name, base_type, display_name, icon, default_ports, category, launch_hint, created_by, created_at;

-- name: DeleteResourcePreset :execrows
DELETE FROM resource_preset WHERE id = @id AND org_id = @org_id;

-- name: DeleteMCPUpstreamTokens :exec
-- The members' tokens of an oauth mcp resource whose server or client
-- changed: they belong to the old issuer and client.
DELETE FROM mcp_upstream_token WHERE resource_id = @resource_id AND org_id = @org_id;
