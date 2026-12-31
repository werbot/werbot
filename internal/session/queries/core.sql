-- name: EndSession :one
-- The end that a gateway reports. It also replaces gateway_lost, which is only what the
-- server took for the end; no gateway reports that reason, so a repeat changes nothing.
UPDATE session
-- Final counters never lower the stored ones; zeros leave them as they are.
SET ended_at = now(), end_reason = @reason::text, lost_at = NULL,
    command = coalesce(nullif(@command::text, ''), command), classes = coalesce(@classes::text[], classes), paths = coalesce(@paths::text[], paths),
    exit_code = sqlc.narg(exit_code)::int, output_sha256 = sqlc.narg(output_sha256)::bytea,
    bytes_up = GREATEST(bytes_up, @bytes_up::bigint), bytes_down = GREATEST(bytes_down, @bytes_down::bigint),
    datagrams_up = GREATEST(datagrams_up, @datagrams_up::bigint), datagrams_down = GREATEST(datagrams_down, @datagrams_down::bigint),
    queries = GREATEST(queries, @queries::bigint)
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND (ended_at IS NULL OR end_reason = 'gateway_lost')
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
-- Who had support access until a day ago counts, as in auditlog: a refusal can
-- arrive after the access ended.
SELECT m.user_id FROM membership m WHERE m.org_id = @org_id AND m.user_id = ANY(@user_ids::uuid[])
UNION
SELECT r.requested_by::uuid FROM support_access_request r
WHERE r.org_id = @org_id AND r.requested_by = ANY(@user_ids::uuid[]) AND r.started_at IS NOT NULL
  AND r.expires_at > now() - interval '1 day';

-- name: SessionOfInstanceExists :one
SELECT EXISTS (SELECT 1 FROM session WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid);

-- name: SessionSupportRequest :one
-- The support access request of a session of the instance on the resource, NULL for
-- a session of a regular member.
SELECT support_request_id FROM session
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND resource_id = @resource_id::uuid;

-- name: SupportAccessLeft :one
-- What is left of a support access in seconds, by the database clock; 0 once it has
-- ended but the membership is not removed yet.
SELECT greatest(extract(epoch FROM expires_at - clock_timestamp()), 0)::float8 AS seconds_left FROM membership
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @support_request_id::uuid AND disabled_at IS NULL;

-- name: OpenAgentSession :one
-- An open session of an agent run served by the instance; a child has no
-- credential (its parent has it).
SELECT agent_run_id::uuid AS agent_run_id, resource_id::uuid AS resource_id FROM session
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND ended_at IS NULL
  AND agent_run_id IS NOT NULL AND resource_id IS NOT NULL AND parent_id IS NULL;

-- name: SessionInOrg :one
SELECT EXISTS (SELECT 1 FROM session WHERE id = @id AND org_id = @org_id);

-- name: EndMissingSessions :many
UPDATE session
SET ended_at = now(), end_reason = @reason::text
WHERE org_id = @org_id AND gateway_instance_id = @instance_id::uuid AND ended_at IS NULL
  AND started_at < now() - make_interval(secs => @list_delay_secs::float8) -- listDelay
  -- a hashed subplan, O(rows + ids) under a generic plan too. NULL closes all.
  AND id NOT IN (SELECT unnest(@active::uuid[]))
RETURNING id, resource_id;

-- name: InstanceSessions :one
-- What a heartbeat of an instance has to settle: whether it leaves out an open session
-- (EndMissingSessions), whether the instance has lost ones or names one that counts as
-- over (FindLostSessions), and which of its sessions somebody asked to end.
SELECT EXISTS (SELECT 1 FROM session o
        WHERE o.org_id = @org_id AND o.gateway_instance_id = @instance_id::uuid AND o.ended_at IS NULL
          AND o.started_at < now() - make_interval(secs => @list_delay_secs::float8) AND o.id NOT IN (SELECT unnest(@active::uuid[])))::bool AS missing,
    (EXISTS (SELECT 1 FROM session l
        WHERE l.org_id = @org_id AND l.gateway_instance_id = @instance_id::uuid AND l.lost_at IS NOT NULL)
     OR EXISTS (SELECT 1 FROM session f
        WHERE f.org_id = @org_id AND f.gateway_instance_id = @instance_id::uuid AND f.end_reason = 'gateway_lost'
          AND f.ended_at > now() - interval '1 hour'
          AND (f.id IN (SELECT unnest(@active::uuid[]))) IS TRUE))::bool AS lost, -- IS TRUE: a hashed subplan, no join
    ARRAY(SELECT t.id FROM session t
        WHERE t.org_id = @org_id AND t.gateway_instance_id = @instance_id::uuid
          AND t.terminate_requested_at IS NOT NULL AND (t.ended_at IS NULL OR t.lost_at IS NOT NULL))::uuid[] AS asked;

-- name: FindLostSessions :many
-- The sessions without a real end that their instance still runs are open again: lost ones,
-- and those that count as over because an older list left them out. The next list comes
-- after 15 seconds, so an hour is enough for these, and no recording is deleted that early.
-- One that somebody else is changing, as a sign-out that asks to end it, is left to the
-- next heartbeat: a wait for it could be a deadlock.
UPDATE session s SET ended_at = NULL, end_reason = NULL, lost_at = NULL
WHERE s.org_id = @org_id AND s.id IN (
    SELECT l.id FROM session l
    WHERE l.org_id = @org_id AND l.gateway_instance_id = @instance_id::uuid AND l.id = ANY(@active::uuid[])
      AND (l.lost_at IS NOT NULL OR l.end_reason = 'gateway_lost' AND l.ended_at > now() - interval '1 hour')
    FOR NO KEY UPDATE SKIP LOCKED)
RETURNING s.id;

-- name: ForgetLostSessions :exec
-- The instance does not run its other lost sessions any more, but those that started after
-- it wrote the list, as in EndMissingSessions.
UPDATE session s SET lost_at = NULL
WHERE s.org_id = @org_id AND s.id IN (
    SELECT l.id FROM session l
    WHERE l.org_id = @org_id AND l.gateway_instance_id = @instance_id::uuid AND l.lost_at IS NOT NULL
      AND l.started_at < now() - make_interval(secs => @list_delay_secs::float8) AND l.id NOT IN (SELECT unnest(@active::uuid[]))
    FOR NO KEY UPDATE SKIP LOCKED);

-- name: LostSessionOrgs :many
-- The organizations with sessions EndLostSessions would end, in random order.
SELECT s.org_id FROM session s
WHERE s.ended_at IS NULL
  AND (s.gateway_instance_id IS NULL OR EXISTS (
        SELECT 1 FROM gateway_instance i
        WHERE i.id = s.gateway_instance_id
          AND coalesce(i.last_seen_at, i.created_at) < now() - make_interval(secs => @lost_after_secs::float8)))
GROUP BY s.org_id
ORDER BY random();

-- name: EndLostSessions :many
-- The oldest sessions of a deleted instance, or of an instance silent for lost_after_secs.
-- The instance may still run them (lost_at), unless it is deleted.
UPDATE session u
SET ended_at = now(), end_reason = CASE WHEN gateway_instance_id IS NULL THEN 'gateway_removed' ELSE 'gateway_lost' END, lost_at = now()
WHERE u.org_id = @org_id AND u.ended_at IS NULL AND u.id IN (
    SELECT s.id FROM session s
    WHERE s.org_id = @org_id AND s.ended_at IS NULL
      AND (s.gateway_instance_id IS NULL OR EXISTS (
            SELECT 1 FROM gateway_instance i
            WHERE i.id = s.gateway_instance_id
              AND coalesce(i.last_seen_at, i.created_at) < now() - make_interval(secs => @lost_after_secs::float8)))
    ORDER BY s.started_at
    LIMIT @batch)
RETURNING u.id, u.resource_id, u.end_reason::text AS end_reason;

-- name: GetSigningKey :one
SELECT ciphertext, key_id, public_key FROM signing_key WHERE id = 1;

-- name: InsertSigningKey :exec
INSERT INTO signing_key (id, ciphertext, key_id, public_key)
VALUES (1, @ciphertext, @key_id, @public_key)
ON CONFLICT (id) DO NOTHING;

-- name: CreateRecording :exec
-- The first call fixes the format, the store, that the chunks are sealed
-- (enc_version 1) and with which key; a later one keeps them.
INSERT INTO recording (session_id, org_id, store, format, enc_version, enc_key)
VALUES (@session_id, @org_id, @store, @format, 1, @enc_key)
ON CONFLICT DO NOTHING;

-- name: SessionResourceType :one
SELECT s.kind, s.command, s.parent_id, r.type
FROM session s
JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.id = @id AND s.org_id = @org_id;

-- name: LockRecording :one
-- The row lock orders concurrent ingest of one session across server replicas.
SELECT chunks, bytes, last_hash, final_hash, format, store, enc_version, enc_key, (deleting_at IS NOT NULL)::bool AS deleting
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

-- name: SealedRecordingExists :one
-- Whether the organization has a recording sealed with its data key.
SELECT EXISTS (SELECT 1 FROM recording WHERE org_id = @org_id AND enc_version = 1);

-- name: GetRecording :one
SELECT store, chunks, bytes, final_hash, manifest_signature, chunk_versions, enc_version, enc_key
FROM recording
WHERE session_id = @session_id AND org_id = @org_id;

-- name: ListSessions :many
-- LEFT JOINs keep the history of deleted users and resources. A person of support has
-- the name of the request, also after the access and without the account. They chose
-- it themselves: support_request_id tells them from everybody else.
SELECT s.id, s.user_id, s.support_request_id, s.resource_id, s.gateway_id, s.client_ip, s.started_at, s.ended_at,
       s.kind, s.target, s.front, s.parent_id,
       (s.ended_at IS NULL AND s.kind = 'terminal' AND s.gateway_instance_id IS NOT NULL)::bool AS live, coalesce(s.command, '')::text AS command, s.classes, s.paths, s.bytes_up, s.bytes_down, s.datagrams_up, s.datagrams_down,
       coalesce((
           SELECT sr.requester_name FROM support_access_request sr WHERE sr.id = s.support_request_id AND sr.org_id = s.org_id
       ), u.login, '')::text AS user_login,
       coalesce(r.name, '')::text AS resource_name, coalesce(r.type, '')::text AS resource_type,
       coalesce(s.end_reason, '')::text AS end_reason,
       coalesce(rec.chunks, 0)::int AS chunks,
       coalesce(rec.bytes, 0)::bigint AS bytes,
       (rec.manifest_signature IS NOT NULL)::bool AS finished,
       (rec.incomplete_at IS NOT NULL)::bool AS incomplete,
       s.queries, coalesce(rec.format, '')::text AS record_format, coalesce(rec.store, '')::text AS record_store,
       -- ponytail: the window counts every matching row per page; switch to an estimate if an organization outgrows it
       (count(*) OVER ())::int AS total,
       (s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL)::bool AS gateway_away,
       (s.terminate_requested_at IS NOT NULL AND (s.ended_at IS NULL OR s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL))::bool AS end_requested,
       (count(*) FILTER (WHERE s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL) OVER ())::int AS gateway_away_total
FROM session s
LEFT JOIN users u ON u.id = s.user_id
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
LEFT JOIN recording rec ON rec.session_id = s.id AND rec.org_id = s.org_id
WHERE s.org_id = @org_id
  AND (sqlc.narg(user_id)::uuid IS NULL OR s.user_id = sqlc.narg(user_id))
  AND (sqlc.narg(resource_id)::uuid IS NULL OR s.resource_id = sqlc.narg(resource_id))
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR s.started_at >= sqlc.narg(from_ts))
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR s.started_at < sqlc.narg(to_ts))
  -- a lost session counts as active: nobody knows that it is over
  AND (@status::text = '' OR (@status::text = 'active') = (s.ended_at IS NULL OR s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL))
  AND (sqlc.narg(id)::uuid IS NULL OR s.id = sqlc.narg(id))
  AND (sqlc.narg(parent_id)::uuid IS NULL OR s.parent_id = sqlc.narg(parent_id))
ORDER BY s.started_at DESC, s.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- name: LockSessionToTerminate :one
-- A set user_id narrows to that user's session; the lock orders terminate against End.
SELECT gateway_instance_id, terminate_requested_at,
       (ended_at IS NULL OR lost_at IS NOT NULL AND gateway_instance_id IS NOT NULL)::bool AS may_run
FROM session
WHERE id = @id AND org_id = @org_id AND (sqlc.narg(user_id)::uuid IS NULL OR user_id = sqlc.narg(user_id))
FOR UPDATE;

-- name: RequestTerminate :exec
UPDATE session
SET terminate_requested_at = now(), terminate_reason = @reason::text
WHERE id = @id AND org_id = @org_id;

-- name: SessionEnd :one
-- Whether the gateway has confirmed the end of the session, or has not been heard for so
-- long that nobody has to wait for that.
SELECT (s.ended_at IS NOT NULL AND s.lost_at IS NULL)::bool AS ended,
       (s.lost_at IS NOT NULL OR NOT EXISTS (SELECT 1 FROM gateway_instance i
            WHERE i.id = s.gateway_instance_id AND i.last_seen_at > now() - interval '45 seconds'))::bool AS gateway_away
FROM session s
WHERE s.id = @id AND s.org_id = @org_id;

-- name: NotifySessionTerminate :exec
SELECT pg_notify('werbot_session_terminate', @payload::text);

-- name: NotifySessionsTerminate :exec
SELECT pg_notify('werbot_session_terminate', payload) FROM unnest(@payloads::text[]) AS payload;

-- name: PendingTerminations :one
-- One row for dbx.ReadInOrg; the partial index session_terminate_pending_idx serves it.
SELECT coalesce(array_agg(id ORDER BY id), '{}')::uuid[] AS ids
FROM session
WHERE org_id = @org_id AND gateway_instance_id = @instance_id::uuid
  AND terminate_requested_at IS NOT NULL AND (ended_at IS NULL OR lost_at IS NOT NULL);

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
          AND coalesce(i.removing_at < now() - interval '30 seconds', true)
        ORDER BY random() LIMIT 1) AS instance_id
FROM resource r
WHERE r.org_id = @org_id AND r.name = @name;

-- name: InstanceReports :one
-- Whether the last heartbeat of the instance had capability; false for a missing one.
SELECT EXISTS (SELECT 1 FROM gateway_instance WHERE id = @id AND org_id = @org_id AND @capability::text = ANY (connectors));

-- name: RelayInstance :one
-- A random online instance of a relayed pool that accepts relayed SSH streams.
SELECT gi.id
FROM gateway g
JOIN gateway_instance gi ON gi.gateway_id = g.id AND gi.org_id = g.org_id
WHERE g.id = @gateway_id AND g.org_id = @org_id AND g.relay
  AND gi.last_seen_at > now() - interval '45 seconds' AND @capability::text = ANY (gi.connectors)
  AND coalesce(gi.removing_at < now() - interval '30 seconds', true)
ORDER BY random() LIMIT 1;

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
-- A session of the organization with whether instance_id serves it and has
-- ended; a child has no credential (its parent has it).
SELECT user_id::uuid AS user_id, resource_id::uuid AS resource_id, agent_run_id, client_ip, app_session_id,
       coalesce(gateway_instance_id = @instance_id::uuid, false)::bool AS own_instance, (ended_at IS NOT NULL)::bool AS ended
FROM session
WHERE id = @id AND org_id = @org_id AND user_id IS NOT NULL AND resource_id IS NOT NULL AND parent_id IS NULL;

-- name: QuerylogRecording :one
-- The chunks of a querylog.ingest job's recording and its session's start.
-- abandoned: the session ended 24 h ago.
SELECT r.chunks, r.chunk_versions, r.final_hash, r.store, r.enc_version, r.enc_key, s.started_at, coalesce(s.ended_at <= now() - interval '24 hours', false)::bool AS abandoned
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.session_id = @session_id AND r.org_id = @org_id;

-- name: InsertQueryEvents :execrows
-- The rows of one querylog chunk of a session, events a JSON array of
-- queryEvent objects; a JSON array becomes a text[] column. Not COPY, which
-- row-level security refuses (Ruling C7).
INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, tables, decision, rows, duration_us, error)
SELECT @org_id::uuid, @session_id::uuid, e.t, e.kind, e.text, e.db, e.classes, e.tables, e.decision, e.rows, e.duration_us, e.error
FROM jsonb_to_recordset(@events::jsonb) AS e(t timestamptz, kind text, text text, db text, classes text[], tables text[],
    decision text, rows bigint, duration_us bigint, error text);

-- name: TerminateUserSessions :many
-- Asks to end every session of a user and of the agent runs the user sponsors that is
-- open, or lost while its instance may still run it, and has no terminate request yet; the
-- instance gets the NOTIFY. gateway_away: it has not been heard for 45 s.
UPDATE session s SET terminate_requested_at = now(), terminate_reason = @reason::text
WHERE s.org_id = @org_id AND s.terminate_requested_at IS NULL
  AND (s.ended_at IS NULL OR s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL)
  AND (s.user_id = @user_id::uuid OR s.agent_run_id IN (
      SELECT r.id FROM agent_run r WHERE r.org_id = @org_id AND r.sponsor_user_id = @user_id::uuid))
RETURNING s.id, s.gateway_instance_id,
    (s.lost_at IS NOT NULL OR NOT EXISTS (SELECT 1 FROM gateway_instance i
        WHERE i.id = s.gateway_instance_id AND i.last_seen_at > now() - interval '45 seconds'))::bool AS gateway_away;

-- name: TerminateSupportSessions :many
-- TerminateUserSessions of at most portion sessions that a support access started. One
-- that somebody else is changing, as another server that asks it to end, is passed over.
WITH asked AS (
    SELECT o.id FROM session o
    WHERE o.org_id = @org_id AND o.support_request_id = @support_request_id::uuid AND o.terminate_requested_at IS NULL
      AND (o.ended_at IS NULL OR o.lost_at IS NOT NULL AND o.gateway_instance_id IS NOT NULL)
    LIMIT @portion::int FOR NO KEY UPDATE SKIP LOCKED)
UPDATE session s SET terminate_requested_at = now(), terminate_reason = @reason::text
FROM asked WHERE s.id = asked.id
RETURNING s.id, s.gateway_instance_id;

-- name: TerminateInstanceSessions :many
-- TerminateSupportSessions for the sessions that the instances may still run.
WITH asked AS (
    SELECT o.id FROM session o
    WHERE o.org_id = @org_id AND o.gateway_instance_id = ANY(@instance_ids::uuid[]) AND o.terminate_requested_at IS NULL
      AND (o.ended_at IS NULL OR o.lost_at IS NOT NULL)
    LIMIT @portion::int FOR NO KEY UPDATE SKIP LOCKED)
UPDATE session s SET terminate_requested_at = now(), terminate_reason = @reason::text
FROM asked WHERE s.id = asked.id
RETURNING s.id, s.gateway_instance_id;

-- name: UnfinishedSessions :many
-- The sessions that the instances may still run, and those whose recording has not arrived
-- yet: of known, or at the first call (no known) of all that ended in the last day. A
-- recording has no row until its first part arrives; recorded are the "<type>/<kind>" that
-- always send one, as every child does. No row and gateway_lost: the session may never have run; it never has
-- with module_unavailable.
-- connected: the instance was heard within 45 s.
SELECT u.id, EXISTS (SELECT 1 FROM gateway_instance i
    WHERE i.id = u.gateway_instance_id AND i.last_seen_at > now() - interval '45 seconds')::bool AS connected
FROM (
    SELECT o.id, o.gateway_instance_id FROM session o
    WHERE o.org_id = @org_id AND o.gateway_instance_id = ANY(@instance_ids::uuid[]) AND o.ended_at IS NULL
    UNION ALL
    SELECT l.id, l.gateway_instance_id FROM session l
    WHERE l.org_id = @org_id AND l.gateway_instance_id = ANY(@instance_ids::uuid[]) AND l.lost_at IS NOT NULL
    UNION ALL
    SELECT e.id, e.gateway_instance_id FROM session e
    LEFT JOIN recording r ON r.session_id = e.id AND r.org_id = e.org_id
    LEFT JOIN resource t ON t.id = e.resource_id AND t.org_id = e.org_id
    WHERE e.org_id = @org_id AND e.gateway_instance_id = ANY(@instance_ids::uuid[]) AND e.ended_at IS NOT NULL AND e.lost_at IS NULL
      AND e.id IN (SELECT unnest(@known::uuid[])
        UNION ALL SELECT j.id FROM session j WHERE @first::bool
          AND j.org_id = @org_id AND j.gateway_instance_id = ANY(@instance_ids::uuid[]) AND j.ended_at > now() - interval '1 day')
      AND CASE WHEN r.session_id IS NULL THEN e.end_reason NOT IN ('gateway_lost', 'module_unavailable') AND (e.parent_id IS NOT NULL OR t.type || '/' || e.kind = ANY(@recorded::text[]))
        ELSE r.verified_at IS NULL AND r.incomplete_at IS NULL END) u;
