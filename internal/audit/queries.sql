-- name: ListAuditEvents :many
-- The LEFT JOIN keeps events of deleted users. Events without an org_id never match.
SELECT e.id, e.actor_user_id, coalesce(u.login, '')::text AS actor_login, e.actor_kind, e.action,
       e.target_type, e.target_id, e.ip, e.data, e.created_at
FROM audit_event e
LEFT JOIN users u ON u.id = e.actor_user_id
WHERE e.org_id = @org_id
  AND (sqlc.narg(id)::uuid IS NULL OR e.id = sqlc.narg(id))
  AND (@action::text = '' OR e.action = @action OR starts_with(e.action, @action || '.'))
  AND (sqlc.narg(actor_user_id)::uuid IS NULL OR e.actor_user_id = sqlc.narg(actor_user_id))
  AND (@target_type::text = '' OR e.target_type = @target_type)
  AND (@target_id::text = '' OR e.target_id = @target_id)
  AND (sqlc.narg(from_ts)::timestamptz IS NULL OR e.created_at >= sqlc.narg(from_ts))
  AND (sqlc.narg(to_ts)::timestamptz IS NULL OR e.created_at < sqlc.narg(to_ts))
ORDER BY e.created_at DESC, e.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- Export (internal/audit/export.Read). A stream is read after the cursor in
-- (xid, id) order and only below the oldest running transaction: a later
-- commit of an earlier xid is never skipped. The bound is part of the
-- statement's own snapshot. Every join carries org_id.

-- name: ReadAuditEvents :many
SELECT e.id, e.actor_user_id, coalesce(u.login, '')::text AS actor_login, coalesce(u.email, '')::text AS actor_email,
       e.actor_kind, e.action, e.target_type, e.target_id, e.ip, e.data, e.created_at, e.xid
FROM audit_event e
LEFT JOIN users u ON u.id = e.actor_user_id
WHERE e.org_id = @org_id::uuid
  AND (e.xid, e.id) > (@cursor_xid::xid8, @cursor_id::uuid)
  AND e.xid < pg_snapshot_xmin(pg_current_snapshot())
ORDER BY e.xid, e.id
LIMIT @lim::int;

-- name: ReadQueryEvents :many
-- The session user is the actor (the sponsor of an agent run).
SELECT q.id, q.session_id, q.t, q.kind, q.text, q.db, q.classes, q.tables, q.decision, q.rows, q.duration_us, q.error,
       q.created_at, q.xid, s.user_id, coalesce(u.login, '')::text AS user_login, coalesce(u.email, '')::text AS user_email,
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
  AND q.xid < pg_snapshot_xmin(pg_current_snapshot())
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
-- detached tables an interrupted run did not drop.
SELECT relname::text AS name
FROM pg_catalog.pg_class
WHERE relkind = 'r' AND pg_table_is_visible(oid)
  AND relname ~ '^(audit_event|query_event)_[0-9]{6}$'
ORDER BY relname;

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
SELECT id, kind, format, categories, config, secret_ciphertext, key_id, enabled,
       cursor_xid, cursor_id, query_cursor_xid, query_cursor_id, chain_hash, chain_event_id
FROM audit_sink
WHERE id = @id AND org_id = @org_id;

-- name: AuditEventXid :one
-- The xid of a read event, for a cursor cut inside a batch.
SELECT xid FROM audit_event WHERE org_id = @org_id::uuid AND id = @id AND created_at = @created_at;

-- name: QueryEventXid :one
SELECT xid FROM query_event WHERE org_id = @org_id AND id = @id AND created_at = @created_at;

-- name: SinkDeliveredAudit :exec
UPDATE audit_sink SET cursor_xid = @cursor_xid::xid8, cursor_id = @cursor_id::uuid,
    chain_hash = @chain_hash, chain_event_id = @chain_event_id
WHERE id = @id AND org_id = @org_id;

-- name: SinkDeliveredQueries :exec
UPDATE audit_sink SET query_cursor_xid = @cursor_xid::xid8, query_cursor_id = @cursor_id::uuid,
    chain_hash = @chain_hash, chain_event_id = @chain_event_id
WHERE id = @id AND org_id = @org_id;

-- name: SinkHealthy :exec
-- Only after the sink's last stream delivered in a Run: every stream works.
UPDATE audit_sink SET last_success_at = now(), last_error = NULL, failing_since = NULL, alerted_at = NULL
WHERE id = @id AND org_id = @org_id;

-- name: SinkFailed :exec
UPDATE audit_sink SET last_error = left(@last_error::text, 1024), failing_since = coalesce(failing_since, now())
WHERE id = @id AND org_id = @org_id;

-- name: DisableGoneSink :exec
-- A re-enabled sink starts a new failing episode.
UPDATE audit_sink SET enabled = false, last_error = 'gone (410)', failing_since = NULL, alerted_at = NULL
WHERE id = @id AND org_id = @org_id;

-- Export schedule (audit.export.schedule). A system job over every
-- organization's sinks.

-- name: ListEnabledSinks :many
SELECT id, org_id, extract(epoch FROM now() - coalesce(last_success_at, created_at))::bigint AS lag_seconds
FROM audit_sink
WHERE enabled
ORDER BY id;

-- name: MarkFailingSinksAlerted :many
-- One alert per failing episode: a success clears alerted_at.
UPDATE audit_sink SET alerted_at = now()
WHERE enabled AND failing_since < now() - interval '1 hour' AND alerted_at IS NULL
RETURNING id, org_id, name, failing_since, coalesce(last_error, '')::text AS last_error;

-- name: SinkManagerEmails :many
SELECT DISTINCT u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role IN ('owner', 'admin')
ORDER BY u.email;
