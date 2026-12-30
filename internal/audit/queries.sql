-- name: ListAuditEvents :many
-- The LEFT JOIN keeps events of deleted users. Events without an org_id never match.
-- A person of support has the name of the request, during the access and after it,
-- when row-level security hides the account. Others are the actor of an event with a
-- request too, the owner who decides about it: the name is only that of its
-- requester. Without the account that is everybody but those of the four actions.
-- A subquery and not a join: it runs for the rows of the page only. The id is a
-- subquery too: row-level security keeps a comparison with the data itself away
-- from the index. Only auditlog writes the key, always an id.
SELECT e.id, e.actor_user_id, coalesce((
           SELECT sr.requester_name FROM support_access_request sr
           WHERE sr.org_id = e.org_id AND sr.id = (SELECT (e.data->>'support_request_id')::uuid)
             AND (sr.requested_by = e.actor_user_id OR (sr.requested_by IS NULL AND e.actor_user_id IS NOT NULL
                  AND e.action NOT IN ('support_access.approve', 'support_access.deny', 'support_access.revoke', 'support_access.end')))
       ), u.login, '')::text AS actor_login, e.actor_kind, e.action,
       e.target_type, e.target_id, e.ip, e.data, e.created_at,
       -- ponytail: the window counts every matching row per page; switch to an estimate if an organization outgrows it
       (count(*) OVER ())::int AS total
FROM audit_event e
LEFT JOIN users u ON u.id = e.actor_user_id
WHERE e.org_id = @org_id
  AND (sqlc.narg(id)::uuid IS NULL OR e.id = sqlc.narg(id))
  AND (@action::text = '' OR e.action = @action OR starts_with(e.action, @action || '.'))
  AND (sqlc.narg(actor_user_id)::uuid IS NULL OR e.actor_user_id = sqlc.narg(actor_user_id))
  -- An actor named by login or email is a member of this organization only.
  AND (@actor::text = '' OR e.actor_user_id IN (
      SELECT m.user_id FROM membership m JOIN users u ON u.id = m.user_id
      WHERE m.org_id = @org_id AND (lower(u.login) = lower(@actor) OR u.email = lower(@actor))))
  AND (@target_type::text = '' OR e.target_type = @target_type)
  AND (@target_id::text = '' OR e.target_id = @target_id)
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR e.created_at >= sqlc.narg(from_ts))
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR e.created_at < sqlc.narg(to_ts))
ORDER BY e.created_at DESC, e.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- name: ListInstanceAuditEvents :many
-- The events of the installation: those without an organization, never one of
-- an organization. The columns are those of ListAuditEvents; actor is any user.
SELECT e.id, e.actor_user_id, coalesce(u.login, '')::text AS actor_login, e.actor_kind, e.action,
       e.target_type, e.target_id, e.ip, e.data, e.created_at,
       (count(*) OVER ())::int AS total
FROM audit_event e
LEFT JOIN users u ON u.id = e.actor_user_id
WHERE e.org_id IS NULL
  AND (@action::text = '' OR e.action = @action OR starts_with(e.action, @action || '.'))
  AND (sqlc.narg(actor_user_id)::uuid IS NULL OR e.actor_user_id = sqlc.narg(actor_user_id))
  AND (@actor::text = '' OR lower(u.login) = lower(@actor) OR u.email = lower(@actor))
  AND (@target_type::text = '' OR e.target_type = @target_type)
  AND (@target_id::text = '' OR e.target_id = @target_id)
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR e.created_at >= sqlc.narg(from_ts))
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR e.created_at < sqlc.narg(to_ts))
ORDER BY e.created_at DESC, e.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- Export (internal/audit/export.Read). A stream is read after the cursor in
-- (xid, id) order and only below the oldest running transaction: a later
-- commit of an earlier xid is never skipped. The bound is part of the
-- statement's own snapshot, a subquery as a whole so that it is computed once
-- and not for every row; it has the offset that the stored numbers have
-- (KeepOrder). Every join carries org_id.

-- name: ReadAuditEvents :many
-- support_name: the name of support as in ListAuditEvents, no element for anybody else.
-- Only a marked event is looked up: an export reads every event.
SELECT e.id, e.actor_user_id, coalesce(u.login, '')::text AS actor_login, coalesce(u.email, '')::text AS actor_email,
       (CASE WHEN e.data ? 'support_request_id' THEN ARRAY(
           SELECT sr.requester_name FROM support_access_request sr
           WHERE sr.org_id = e.org_id AND sr.id = (SELECT (e.data->>'support_request_id')::uuid)
             AND (sr.requested_by = e.actor_user_id OR (sr.requested_by IS NULL AND e.actor_user_id IS NOT NULL
                  AND e.action NOT IN ('support_access.approve', 'support_access.deny', 'support_access.revoke', 'support_access.end')))
       ) END)::text[] AS support_name,
       e.actor_kind, e.action, e.target_type, e.target_id, e.ip, e.data, e.created_at, e.xid
FROM audit_event e
LEFT JOIN users u ON u.id = e.actor_user_id
WHERE e.org_id = @org_id::uuid
  AND (e.xid, e.id) > (@cursor_xid::xid8, @cursor_id::uuid)
  AND e.xid < (SELECT (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + i.xid_offset)::text::xid8 FROM installation i)
ORDER BY e.xid, e.id
LIMIT @lim::int;

-- name: ReadQueryEvents :many
-- The session user is the actor (the sponsor of an agent run). Support has the name of
-- the request, and its id beside it: they chose the name themselves.
SELECT q.id, q.session_id, q.t, q.kind, q.text, q.db, q.classes, q.tables, q.decision, q.rows, q.duration_us, q.error,
       q.created_at, q.xid, s.user_id, s.support_request_id, coalesce(CASE WHEN s.support_request_id IS NOT NULL THEN (
           SELECT sr.requester_name FROM support_access_request sr WHERE sr.id = s.support_request_id AND sr.org_id = s.org_id
       ) END, u.login, '')::text AS user_login,
       (CASE WHEN s.support_request_id IS NULL THEN coalesce(u.email, '') ELSE '' END)::text AS user_email,
       s.client_ip, coalesce(s.kind, '')::text AS session_kind, s.agent_run_id, s.resource_id,
       coalesce(r.name, '')::text AS resource_name, coalesce(r.type, '')::text AS resource_type,
       coalesce(a.name, '')::text AS agent_name
FROM query_event q
LEFT JOIN session s ON s.id = q.session_id AND s.org_id = q.org_id
LEFT JOIN users u ON u.id = s.user_id
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
LEFT JOIN agent_run ar ON ar.id = s.agent_run_id AND ar.org_id = s.org_id
LEFT JOIN agent a ON a.id = ar.agent_id AND a.org_id = ar.org_id
WHERE q.org_id = @org_id::uuid
  AND (q.xid, q.id) > (@cursor_xid::xid8, @cursor_id::uuid)
  AND q.xid < (SELECT (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + i.xid_offset)::text::xid8 FROM installation i)
ORDER BY q.xid, q.id
LIMIT @lim::int;

-- name: EnrichResources :many
-- session.deny names the resource; other events carry its id.
SELECT id, name, type FROM resource
WHERE org_id = @org_id::uuid AND (id = ANY(@ids::uuid[]) OR name = ANY(@names::text[]));

-- name: EnrichSessions :many
SELECT s.id, s.kind, s.agent_run_id, coalesce(r.name, '')::text AS resource_name, coalesce(r.type, '')::text AS resource_type
FROM session s
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.org_id = @org_id::uuid AND s.id = ANY(@ids::uuid[]);

-- name: EnrichRuns :many
SELECT ar.id, a.name
FROM agent_run ar
JOIN agent a ON a.id = ar.agent_id AND a.org_id = ar.org_id
WHERE ar.org_id = @org_id::uuid AND ar.id = ANY(@ids::uuid[]);

-- Retention (audit.retention, Retention.Run). A system job: it reads the
-- sinks of every organization.

-- name: ListSinkCursors :many
-- Every sink, disabled ones included: each is told of the events it lost.
SELECT id, org_id, categories, cursor_xid, cursor_id, query_cursor_xid, query_cursor_id
FROM audit_sink
ORDER BY id;

-- name: ListMonthTables :many
-- The monthly tables of audit_event and query_event: partitions, and
-- detached tables an interrupted run did not drop. One whose detach is pending is
-- first: until that is over PostgreSQL detaches no other month of its parent.
SELECT c.relname::text AS name, (i.inhrelid IS NOT NULL AND NOT i.inhdetachpending)::bool AS attached
FROM pg_catalog.pg_class c
LEFT JOIN pg_catalog.pg_inherits i ON i.inhrelid = c.oid
WHERE c.relkind = 'r' AND pg_table_is_visible(c.oid)
  AND c.relname ~ '^(audit_event|query_event)_[0-9]{6}$'
ORDER BY coalesce(i.inhdetachpending, false) DESC, c.relname;

-- name: DetachPending :many
-- No row: the table is detached; false: attached; true: an interrupted
-- DETACH … CONCURRENTLY is pending.
SELECT inhdetachpending AS pending FROM pg_catalog.pg_inherits WHERE inhrelid = to_regclass(@name::text);

-- Export run (internal/audit/export.Run). The run transaction locks and reads
-- without an xid and writes only after Deliver, so it never holds back
-- pg_snapshot_xmin for other sinks while it waits on a receiver.

-- name: TryLockSink :one
-- One executor per sink; Update and Reset take LockSink on the same key.
SELECT pg_try_advisory_xact_lock(1464156738, hashtext(sqlc.arg(sink_id)::uuid::text)) AS locked;

-- name: LockSink :exec
SELECT pg_advisory_xact_lock(1464156738, hashtext(sqlc.arg(sink_id)::uuid::text));

-- name: GetSinkForExport :one
-- No row for a blocked organization, whose job can have waited in the queue. ahead: a
-- cursor is above the counter of PostgreSQL, so new events would be behind it.
SELECT k.id, k.kind, k.format, k.categories, k.config, k.secret_ciphertext, k.key_id, k.enabled,
       k.cursor_xid, k.cursor_id, k.query_cursor_xid, k.query_cursor_id, k.chain_hash, k.chain_event_id, coalesce(k.last_error, '')::text AS last_error,
       (greatest(k.cursor_xid, k.query_cursor_xid)::text::bigint
           > pg_snapshot_xmax(pg_current_snapshot())::text::bigint + (SELECT i.xid_offset FROM installation i))::bool AS ahead
FROM audit_sink k
WHERE k.id = @id AND k.org_id = @org_id AND NOT EXISTS (SELECT 1 FROM organization o WHERE o.id = k.org_id AND o.state = 'blocked');

-- name: SinkDelivered :exec
-- Moves the cursor of @stream ('audit' or 'queries') and the chain.
UPDATE audit_sink SET
    cursor_xid = CASE WHEN @stream::text = 'queries' THEN cursor_xid ELSE @cursor_xid::xid8 END,
    cursor_id = CASE WHEN @stream::text = 'queries' THEN cursor_id ELSE @cursor_id::uuid END,
    query_cursor_xid = CASE WHEN @stream::text = 'queries' THEN @cursor_xid::xid8 ELSE query_cursor_xid END,
    query_cursor_id = CASE WHEN @stream::text = 'queries' THEN @cursor_id::uuid ELSE query_cursor_id END,
    chain_hash = @chain_hash, chain_event_id = @chain_event_id
WHERE id = @id AND org_id = @org_id;

-- name: SinkHealthy :exec
-- Only after the sink's last stream delivered in a Run: every stream works.
UPDATE audit_sink SET last_success_at = now(), last_error = NULL, failing_since = NULL, alerted_at = NULL
WHERE id = @id AND org_id = @org_id;

-- name: SinkFailed :exec
UPDATE audit_sink SET last_error = left(@last_error::text, 1024), failing_since = coalesce(failing_since, now())
WHERE id = @id AND org_id = @org_id AND enabled;

-- name: DisableGoneSink :exec
-- A re-enabled sink starts a new failing episode.
UPDATE audit_sink SET enabled = false, last_error = 'gone (410)', failing_since = NULL, alerted_at = NULL
WHERE id = @id AND org_id = @org_id;

-- Export schedule (audit.export.schedule). A system job over every
-- organization's sinks. Nothing leaves a blocked organization: its sinks wait, are not
-- behind and alert nobody, and go on from their cursors when it is not blocked any more.

-- name: ListEnabledSinks :many
SELECT k.id, k.org_id
FROM audit_sink k
WHERE k.enabled AND NOT EXISTS (SELECT 1 FROM organization o WHERE o.id = k.org_id AND o.state = 'blocked')
ORDER BY k.id;

-- name: SinkLags :many
-- The time since the last run without an error, or the age of the first event after the
-- cursor when that is more: a run finds nothing while an older transaction is open. Every
-- event after the cursor waits, as a run also moves it over those the sink does not take.
SELECT k.id, extract(epoch FROM now() - least(coalesce(k.last_success_at, k.created_at),
    (SELECT e.created_at FROM audit_event e
     WHERE e.org_id = k.org_id AND (e.xid, e.id) > (k.cursor_xid, k.cursor_id) ORDER BY e.xid, e.id LIMIT 1),
    (SELECT q.created_at FROM query_event q
     WHERE k.categories && '{queries,tool_calls}' AND q.org_id = k.org_id
       AND (q.xid, q.id) > (k.query_cursor_xid, k.query_cursor_id) ORDER BY q.xid, q.id LIMIT 1)))::bigint AS lag_seconds
FROM audit_sink k
WHERE (sqlc.narg(org_id)::uuid IS NULL AND k.enabled AND NOT EXISTS (SELECT 1 FROM organization o WHERE o.id = k.org_id AND o.state = 'blocked'))
   OR k.org_id = sqlc.narg(org_id)::uuid
ORDER BY k.id;

-- name: MarkFailingSinksAlerted :many
-- One alert per failing episode: a success clears alerted_at.
UPDATE audit_sink k SET alerted_at = now()
WHERE k.enabled AND k.failing_since < now() - interval '1 hour' AND k.alerted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM organization o WHERE o.id = k.org_id AND o.state = 'blocked')
RETURNING k.id, k.org_id, k.name, k.failing_since, coalesce(k.last_error, '')::text AS last_error;

-- name: SinkManagerEmails :many
-- The enabled owners and admins, without support.
SELECT DISTINCT u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role IN ('owner', 'admin') AND m.disabled_at IS NULL AND m.support_request_id IS NULL
ORDER BY u.email;

-- Sink API (AuditSinkService, Sinks). Update and Reset check the sink's org
-- with SinkExists, then take LockSink, before any write: they wait for a
-- running export without holding an xid (Ruling G11), and a caller of
-- another org never touches the lock.

-- name: SinkExists :one
SELECT EXISTS (SELECT 1 FROM audit_sink WHERE id = @id AND org_id = @org_id) AS found;

-- name: ListSinks :many
SELECT id, name, kind, format, categories, config, (secret_ciphertext IS NOT NULL)::bool AS has_secret, enabled,
       last_success_at, last_error, failing_since, created_at
FROM audit_sink
WHERE org_id = @org_id AND (sqlc.narg(id)::uuid IS NULL OR id = sqlc.narg(id))
ORDER BY name;

-- name: CreateSink :one
-- The cursors keep their defaults: the current snapshot (Ruling G8).
INSERT INTO audit_sink (org_id, name, kind, format, categories, config, secret_ciphertext, key_id, enabled, created_by)
VALUES (@org_id, @name, @kind, @format, @categories, @config, @secret_ciphertext, @key_id, @enabled, @created_by)
RETURNING id;

-- name: UpdateSink :exec
-- Re-enabling a sink starts a new failing episode: the old one never alerts.
-- Without a new secret the stored one is not written: its key may be replaced
-- while the update runs.
UPDATE audit_sink SET name = @name, format = @format, categories = @categories, config = @config,
    secret_ciphertext = coalesce(sqlc.narg(secret_ciphertext), secret_ciphertext), key_id = coalesce(sqlc.narg(key_id), key_id),
    enabled = @enabled::bool,
    failing_since = CASE WHEN enabled OR NOT @enabled::bool THEN failing_since END,
    alerted_at = CASE WHEN enabled OR NOT @enabled::bool THEN alerted_at END
WHERE id = @id AND org_id = @org_id;

-- name: DeleteSink :one
DELETE FROM audit_sink WHERE id = @id AND org_id = @org_id RETURNING name;

-- name: ResetSink :execrows
-- Each cursor goes to the first event written at or after from, never past
-- the current snapshot; the nil uuid takes every event of that xid.
UPDATE audit_sink s SET
    cursor_xid = least((SELECT min(e.xid) FROM audit_event e WHERE e.org_id = @org_id::uuid AND e.created_at >= @from_ts::timestamptz),
                       (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + (SELECT i.xid_offset FROM installation i))::text::xid8),
    cursor_id = '00000000-0000-0000-0000-000000000000',
    query_cursor_xid = least((SELECT min(q.xid) FROM query_event q WHERE q.org_id = @org_id::uuid AND q.created_at >= @from_ts::timestamptz),
                             (pg_snapshot_xmin(pg_current_snapshot())::text::bigint + (SELECT i.xid_offset FROM installation i))::text::xid8),
    query_cursor_id = '00000000-0000-0000-0000-000000000000'
WHERE s.id = @id AND s.org_id = @org_id::uuid;
