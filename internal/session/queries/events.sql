-- Structured events of one session (sdk Sessions.Events): its command, its
-- query events and the audit events that target it, from its start.

-- name: SessionEventSources :one
-- The session's start, command and classes and how many query and audit
-- events it has; no row for a session outside the organization.
SELECT s.started_at, coalesce(s.command, '')::text AS command, coalesce(s.classes, '{}')::text[] AS classes,
       (SELECT count(*) FROM query_event q
        WHERE q.org_id = s.org_id AND q.session_id = s.id AND q.created_at >= s.started_at) AS query_events,
       (SELECT count(*) FROM audit_event a
        WHERE a.org_id = s.org_id AND a.target_type = 'session' AND a.target_id = s.id::text
          AND a.created_at >= s.started_at AND a.created_at < now()) AS audit_events
FROM session s
WHERE s.id = @id AND s.org_id = @org_id;

-- name: SessionQueryEvents :many
-- The first head and the last tail query events of the session by time, on
-- query_event_org_session_idx; created_at prunes the partitions before the
-- start. With at most head + tail events these are all of them.
SELECT e.t, e.kind, e.text, e.decision, e.error, e.classes, e.tables, e.rows FROM (
    (SELECT q.id, q.t, q.kind, q.text, q.decision, q.error, q.classes, q.tables, q.rows FROM query_event q
     WHERE q.org_id = @org_id AND q.session_id = @session_id AND q.created_at >= @started_at
     ORDER BY q.t, q.id LIMIT @head::bigint)
    UNION
    (SELECT q.id, q.t, q.kind, q.text, q.decision, q.error, q.classes, q.tables, q.rows FROM query_event q
     WHERE q.org_id = @org_id AND q.session_id = @session_id AND q.created_at >= @started_at
     ORDER BY q.t DESC, q.id DESC LIMIT @tail::bigint)
) e
ORDER BY e.t, e.id;

-- name: SessionAuditEvents :many
-- The first head and the last tail audit events that target the session, by
-- time: a refused command as its command, classes and decision deny, any
-- other action with its reason. session.start, .end and .deny target the
-- resource and are not among them.
SELECT e.created_at, e.action,
       (CASE WHEN e.action = 'session.command_denied' THEN coalesce(e.data->>'command', '')
             ELSE coalesce(e.data->>'reason', '') END)::text AS text,
       (CASE WHEN e.action = 'session.command_denied' THEN 'deny' ELSE '' END)::text AS decision,
       ARRAY(SELECT jsonb_array_elements_text(CASE WHEN e.action = 'session.command_denied'
             AND jsonb_typeof(e.data->'classes') = 'array' THEN e.data->'classes' END))::text[] AS classes
FROM (
    (SELECT a.id, a.created_at, a.action, a.data FROM audit_event a
     WHERE a.org_id = @org_id::uuid AND a.target_type = 'session' AND a.target_id = @session_id::text
       AND a.created_at >= @started_at AND a.created_at < now()
     ORDER BY a.created_at, a.id LIMIT @head::bigint)
    UNION
    (SELECT a.id, a.created_at, a.action, a.data FROM audit_event a
     WHERE a.org_id = @org_id::uuid AND a.target_type = 'session' AND a.target_id = @session_id::text
       AND a.created_at >= @started_at AND a.created_at < now()
     ORDER BY a.created_at DESC, a.id DESC LIMIT @tail::bigint)
) e
ORDER BY e.created_at, e.id;
