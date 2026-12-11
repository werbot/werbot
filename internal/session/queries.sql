-- name: EndSession :one
UPDATE session
-- Final counters never lower the stored ones; zeros leave them as they are.
SET ended_at = now(), end_reason = @reason::text,
    command = coalesce(nullif(@command::text, ''), command), classes = coalesce(@classes::text[], classes), paths = coalesce(@paths::text[], paths),
    exit_code = sqlc.narg(exit_code)::int, output_sha256 = sqlc.narg(output_sha256)::bytea,
    bytes_up = GREATEST(bytes_up, @bytes_up::bigint), bytes_down = GREATEST(bytes_down, @bytes_down::bigint),
    datagrams_up = GREATEST(datagrams_up, @datagrams_up::bigint), datagrams_down = GREATEST(datagrams_down, @datagrams_down::bigint),
    queries = GREATEST(queries, @queries::bigint)
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND ended_at IS NULL
RETURNING resource_id;

-- name: UpdateSessionCounters :exec
-- One statement for a batch; only open sessions of the instance, never lowering a counter.
UPDATE session s
SET bytes_up = GREATEST(s.bytes_up, c.bytes_up), bytes_down = GREATEST(s.bytes_down, c.bytes_down),
    datagrams_up = GREATEST(s.datagrams_up, c.datagrams_up), datagrams_down = GREATEST(s.datagrams_down, c.datagrams_down)
FROM (SELECT unnest(@ids::uuid[]) AS id, unnest(@bytes_up::bigint[]) AS bytes_up, unnest(@bytes_down::bigint[]) AS bytes_down,
             unnest(@datagrams_up::bigint[]) AS datagrams_up, unnest(@datagrams_down::bigint[]) AS datagrams_down) c
WHERE s.id = c.id AND s.org_id = @org_id AND s.gateway_instance_id = @instance_id::uuid AND s.ended_at IS NULL;

-- name: ResourceIDsByName :many
SELECT name, id FROM resource WHERE org_id = @org_id AND name = ANY(@names::text[]);

-- name: MembersAmong :many
SELECT user_id FROM membership WHERE org_id = @org_id AND user_id = ANY(@user_ids::uuid[]);

-- name: SessionOfInstanceExists :one
SELECT EXISTS (SELECT 1 FROM session WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid);

-- name: OpenAgentSession :one
-- An open session of an agent run served by the instance.
SELECT agent_run_id::uuid AS agent_run_id, resource_id::uuid AS resource_id FROM session
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND ended_at IS NULL
  AND agent_run_id IS NOT NULL AND resource_id IS NOT NULL;

-- name: SessionInOrg :one
SELECT EXISTS (SELECT 1 FROM session WHERE id = @id AND org_id = @org_id);

-- name: EndMissingSessions :many
UPDATE session
SET ended_at = now(), end_reason = @reason::text
WHERE org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND ended_at IS NULL
  AND started_at < now() - interval '1 minute'
  -- a hashed subplan, O(rows + ids) under a generic plan too. NULL closes all.
  AND id NOT IN (SELECT unnest(@active::uuid[]))
RETURNING id, resource_id;

-- name: EndLostSessions :many
-- Sessions of a deleted instance, or of an instance silent for lost_after_secs.
UPDATE session s
SET ended_at = now(), end_reason = 'gateway_lost'
WHERE s.ended_at IS NULL
  AND (s.gateway_instance_id IS NULL OR EXISTS (
        SELECT 1 FROM gateway_instance i
        WHERE i.id = s.gateway_instance_id
          AND coalesce(i.last_seen_at, i.created_at) < now() - make_interval(secs => @lost_after_secs::float8)))
RETURNING s.id, s.org_id, s.resource_id;

-- name: GetSigningKey :one
SELECT ciphertext, key_id, public_key FROM signing_key WHERE id = 1;

-- name: InsertSigningKey :exec
INSERT INTO signing_key (id, ciphertext, key_id, public_key)
VALUES (1, @ciphertext, @key_id, @public_key)
ON CONFLICT (id) DO NOTHING;

-- name: CreateRecording :exec
-- The first call fixes the format; a later one keeps it.
INSERT INTO recording (session_id, org_id, store, format)
VALUES (@session_id, @org_id, @store, @format)
ON CONFLICT DO NOTHING;

-- name: SessionResourceType :one
SELECT s.kind, s.command, r.type
FROM session s
JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.id = @id AND s.org_id = @org_id;

-- name: LockRecording :one
-- The row lock orders concurrent ingest of one session across server replicas.
SELECT chunks, bytes, last_hash, final_hash, format
FROM recording
WHERE session_id = @session_id AND org_id = @org_id
FOR UPDATE;

-- name: AppendRecordingChunk :exec
-- A recording started before versions were kept (fewer versions than
-- chunks) gets none for its later chunks either.
UPDATE recording
SET chunks = chunks + 1, bytes = bytes + @size::bigint, last_hash = @last_hash,
    chunk_versions = CASE WHEN cardinality(chunk_versions) = chunks
        THEN array_append(chunk_versions, @version::text) ELSE chunk_versions END
WHERE session_id = @session_id AND org_id = @org_id;

-- name: FinishRecording :exec
UPDATE recording
SET final_hash = @final_hash, manifest_signature = @manifest_signature, manifest_version = @manifest_version, verified_at = now()
WHERE session_id = @session_id AND org_id = @org_id;

-- name: GetRecording :one
SELECT store, chunks, bytes, final_hash, manifest_signature, chunk_versions
FROM recording
WHERE session_id = @session_id AND org_id = @org_id;

-- name: ListSessions :many
-- LEFT JOINs keep the history of deleted users and resources.
SELECT s.id, s.user_id, s.resource_id, s.gateway_id, s.client_ip, s.started_at, s.ended_at,
       s.kind, s.target, s.front,
       (s.ended_at IS NULL AND s.kind = 'terminal' AND s.gateway_instance_id IS NOT NULL)::bool AS live, coalesce(s.command, '')::text AS command, s.classes, s.paths, s.bytes_up, s.bytes_down, s.datagrams_up, s.datagrams_down,
       coalesce(u.login, '')::text AS user_login,
       coalesce(r.name, '')::text AS resource_name,
       coalesce(s.end_reason, '')::text AS end_reason,
       coalesce(rec.chunks, 0)::int AS chunks,
       coalesce(rec.bytes, 0)::bigint AS bytes,
       (rec.manifest_signature IS NOT NULL)::bool AS finished,
       s.queries, coalesce(rec.format, '')::text AS record_format,
       -- ponytail: the window counts every matching row per page; switch to an estimate if an organization outgrows it
       (count(*) OVER ())::int AS total
FROM session s
LEFT JOIN users u ON u.id = s.user_id
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
LEFT JOIN recording rec ON rec.session_id = s.id AND rec.org_id = s.org_id
WHERE s.org_id = @org_id
  AND (sqlc.narg(user_id)::uuid IS NULL OR s.user_id = sqlc.narg(user_id))
  AND (sqlc.narg(resource_id)::uuid IS NULL OR s.resource_id = sqlc.narg(resource_id))
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR s.started_at >= sqlc.narg(from_ts))
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR s.started_at < sqlc.narg(to_ts))
  AND (@status::text = '' OR (@status::text = 'active') = (s.ended_at IS NULL))
  AND (sqlc.narg(id)::uuid IS NULL OR s.id = sqlc.narg(id))
ORDER BY s.started_at DESC, s.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- name: LockSessionToTerminate :one
-- A set user_id narrows to that user's session; the lock orders terminate against End.
SELECT gateway_instance_id, ended_at, terminate_requested_at
FROM session
WHERE id = @id AND org_id = @org_id AND (sqlc.narg(user_id)::uuid IS NULL OR user_id = sqlc.narg(user_id))
FOR UPDATE;

-- name: RequestTerminate :exec
UPDATE session
SET terminate_requested_at = now(), terminate_reason = @reason::text
WHERE id = @id AND org_id = @org_id;

-- name: NotifySessionTerminate :exec
SELECT pg_notify('werbot_session_terminate', @payload::text);

-- name: PendingTerminations :one
-- One row for dbx.ReadInOrg; the partial index session_terminate_pending_idx serves it.
SELECT coalesce(array_agg(id ORDER BY id), '{}')::uuid[] AS ids
FROM session
WHERE org_id = @org_id AND gateway_instance_id = @instance_id::uuid
  AND terminate_requested_at IS NOT NULL AND ended_at IS NULL;

-- name: ObservableSession :one
-- The instance of a live terminal session; a set user_id narrows to that user's session.
SELECT gateway_instance_id::uuid AS instance_id
FROM session
WHERE id = @id AND org_id = @org_id AND (sqlc.narg(user_id)::uuid IS NULL OR user_id = sqlc.narg(user_id))
  AND ended_at IS NULL AND kind = 'terminal' AND gateway_instance_id IS NOT NULL;

-- name: ModeratableSession :one
-- The instance of a live terminal or stream session of a user other than user_id.
SELECT gateway_instance_id::uuid AS instance_id
FROM session
WHERE id = @id AND org_id = @org_id AND user_id IS DISTINCT FROM @user_id::uuid
  AND ended_at IS NULL AND kind IN ('terminal', 'stream') AND gateway_instance_id IS NOT NULL;

-- name: TerminalTarget :one
-- The resource by name with a random online instance of its pool serving its
-- type; instance_id is NULL (scanned as uuid.Nil) without a pool or an online instance.
SELECT r.id AS resource_id,
       (SELECT i.id FROM gateway_instance i
        WHERE r.gateway_id IS NOT NULL AND i.gateway_id = r.gateway_id AND i.org_id = r.org_id
          AND i.last_seen_at > now() - interval '45 seconds' AND r.type = ANY(i.connectors)
        ORDER BY random() LIMIT 1) AS instance_id
FROM resource r
WHERE r.org_id = @org_id AND r.name = @name;

-- name: InsertStreamTicket :one
INSERT INTO stream_ticket (org_id, mode, session_id, resource_id, user_id, cols, rows,
                           gateway_instance_id, target_server_id, client_ip, user_session_id,
                           agent_run_id, command, target, tool_call_id, expires_at)
VALUES (@org_id, @mode, sqlc.narg(session_id), sqlc.narg(resource_id), @user_id, @cols, @rows,
        @gateway_instance_id, @target_server_id, sqlc.narg(client_ip), sqlc.narg(user_session_id),
        sqlc.narg(agent_run_id), sqlc.narg(command), sqlc.narg(target), sqlc.narg(tool_call_id),
        now() + make_interval(secs => @ttl_secs::float8))
RETURNING *;

-- name: LiveAgentRun :one
-- Whether id is a running, unexpired run of agent_id sponsored by user_id.
SELECT EXISTS (SELECT 1 FROM agent_run
               WHERE id = @id AND org_id = @org_id AND agent_id = @agent_id AND sponsor_user_id = @user_id
                 AND status = 'running' AND expires_at > now());

-- name: ConsumeStreamTicket :one
UPDATE stream_ticket SET used_at = now()
WHERE id = @id AND used_at IS NULL AND expires_at > now()
RETURNING *;

-- name: ClaimModerateTicket :one
-- Readdresses an unspent, unexpired moderate ticket of user_id for session_id
-- from the same cookie session (NULL: none) to the replica target.
UPDATE stream_ticket SET target_server_id = @target
WHERE id = @id AND org_id = @org_id AND user_id = @user_id AND session_id = @session_id AND mode = 'moderate'
  AND user_session_id IS NOT DISTINCT FROM sqlc.narg(user_session_id) AND used_at IS NULL AND expires_at > now()
RETURNING *;

-- name: LookupStreamTicket :one
SELECT sqlc.embed(t), u.login, coalesce(r.name, '')::text AS resource_name
FROM stream_ticket t
JOIN users u ON u.id = t.user_id
LEFT JOIN resource r ON r.id = t.resource_id AND r.org_id = t.org_id
WHERE t.id = @id AND t.org_id = @org_id AND t.gateway_instance_id = @instance_id AND t.expires_at > now();

-- name: DeleteExpiredStreamTickets :execrows
DELETE FROM stream_ticket WHERE expires_at < now() - make_interval(secs => @after_secs::float8);

-- name: OpenSession :one
-- A session of the organization with whether instance_id serves it and has ended.
SELECT user_id::uuid AS user_id, resource_id::uuid AS resource_id, agent_run_id, client_ip,
       coalesce(gateway_instance_id = @instance_id::uuid, false)::bool AS own_instance, (ended_at IS NOT NULL)::bool AS ended
FROM session
WHERE id = @id AND org_id = @org_id AND user_id IS NOT NULL AND resource_id IS NOT NULL;

-- name: QuerylogRecording :one
-- The chunks of a querylog.ingest job's recording and its session's start.
-- abandoned: the session ended 24 h ago, so a chunk still missing never comes.
SELECT r.chunks, r.chunk_versions, r.final_hash, s.started_at, coalesce(s.ended_at <= now() - interval '24 hours', false)::bool AS abandoned
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.session_id = @session_id AND r.org_id = @org_id;

-- name: InsertQueryEvents :copyfrom
INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, tables, decision, rows, duration_us, error)
VALUES (@org_id, @session_id, @t, @kind, @text, @db, @classes, @tables, @decision, @rows, @duration_us, @error);

-- name: FindRecordings :many
-- The finished recordings of the organization of any of the sessions, users
-- or resources whose [started_at, ended_at] intersects (after, before); a
-- NULL bound is open. A recording finished before its session ended ends
-- when it was finished (verified_at).
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id AND r.manifest_signature IS NOT NULL
  AND (s.id = ANY(@session_ids::uuid[]) OR s.user_id = ANY(@user_ids::uuid[]) OR s.resource_id = ANY(@resource_ids::uuid[]))
  AND (sqlc.narg('after')::timestamptz IS NULL OR coalesce(s.ended_at, r.verified_at, s.started_at) > sqlc.narg('after'))
  AND (sqlc.narg('before')::timestamptz IS NULL OR s.started_at < sqlc.narg('before'))
ORDER BY s.started_at, s.id;

-- name: SetRecordingRetainUntil :exec
-- A lock never shortens the time a recording is kept until.
UPDATE recording
SET retain_until = greatest(coalesce(retain_until, @retain_until::timestamptz), @retain_until::timestamptz)
WHERE session_id = @session_id AND org_id = @org_id;

-- Recording retention (recording.retention). A system job over every
-- organization with recording_retention set.

-- name: RecordingRetentionOrgs :many
SELECT org_id, (now() - recording_retention)::timestamptz AS before
FROM org_setting
WHERE recording_retention IS NOT NULL;

-- name: RetentionCandidates :many
-- One page of the recordings due for deletion at now, of every organization,
-- after the (ended_at, session_id) cursor: retain_until passed, or no
-- retain_until and the organization's recording_retention elapsed. The
-- columns are those of FindRecordings.
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
LEFT JOIN org_setting o ON o.org_id = r.org_id
WHERE s.ended_at IS NOT NULL
  AND ((r.retain_until IS NOT NULL AND r.retain_until <= sqlc.arg('now')::timestamptz)
    OR (r.retain_until IS NULL AND s.ended_at + o.recording_retention < sqlc.arg('now')::timestamptz))
  AND (s.ended_at, r.session_id) > (@after_ended::timestamptz, @after_session::uuid)
ORDER BY s.ended_at, r.session_id
LIMIT @lim::int;

-- name: DeleteRecordings :execrows
DELETE FROM recording WHERE org_id = @org_id AND session_id = ANY(@session_ids::uuid[]);

-- name: TerminateUserSessions :many
-- Asks to end every open session of a user and of the agent runs the user
-- sponsors that has no terminate request yet; the instance gets the NOTIFY.
UPDATE session s SET terminate_requested_at = now(), terminate_reason = @reason::text
WHERE s.org_id = @org_id AND s.ended_at IS NULL AND s.terminate_requested_at IS NULL
  AND (s.user_id = @user_id::uuid OR s.agent_run_id IN (
      SELECT r.id FROM agent_run r WHERE r.org_id = @org_id AND r.sponsor_user_id = @user_id::uuid))
RETURNING s.id, s.gateway_instance_id;
