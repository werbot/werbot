-- Decision history (policy simulation): recorded access decisions of an
-- organization in [from_at, to_at), newest first, at most lim per source.
-- A record without a user or a known resource is left out; a denial keeps
-- the user id of a member removed since or of a deleted account (Ruling T4a2-d),
-- a session of a deleted account has none.

-- name: HistorySessions :many
-- Allowed sessions. An agent's session names its run, the run's agent and its
-- sponsor as the user. db_name is that of the session.start audit row the
-- start statement wrote (data.session_id); created_at within a minute of
-- started_at keeps the lookup to one partition and few rows. Each bound is a
-- subquery: row-level security keeps one computed in the comparison away from
-- the index.
SELECT s.id, s.started_at, coalesce(r.sponsor_user_id, s.user_id)::uuid AS user_id, r.agent_id, r.id AS run_id,
       s.resource_id::uuid AS resource_id, s.kind, coalesce(s.command, '')::text AS command,
       coalesce(s.classes, '{}')::text[] AS classes, s.client_ip,
       coalesce((SELECT a.data->>'db_name' FROM audit_event a
                 WHERE a.org_id = s.org_id AND a.action = 'session.start' AND a.data->>'session_id' = s.id::text
                   AND a.created_at BETWEEN (SELECT s.started_at - interval '1 minute') AND (SELECT s.started_at + interval '1 minute')
                 ORDER BY a.created_at, a.id LIMIT 1), '')::text AS db_name
FROM session s
LEFT JOIN agent_run r ON r.id = s.agent_run_id AND r.org_id = s.org_id
WHERE s.org_id = @org_id AND s.started_at >= @from_at AND s.started_at < @to_at
  AND s.user_id IS NOT NULL AND s.resource_id IS NOT NULL
ORDER BY s.started_at DESC, s.id DESC
LIMIT @lim::bigint;

-- name: HistoryDenies :many
-- session.deny rows of the given reasons. The user is the actor, else the
-- sponsor of data.agent_run_id; the resource is target_id as an id or as a
-- name of the organization, the id first when another resource has it as
-- its name. classes are those of an agent's denial.
-- A user removed from the organization after the denial stays: the user id
-- is not looked up in users (row-level security hides non-members), as in
-- HistorySessions.
SELECT e.id, e.created_at, coalesce(e.actor_user_id, r.sponsor_user_id)::uuid AS user_id, r.agent_id, r.id AS run_id, res.id AS resource_id,
       coalesce(e.data->>'kind', '')::text AS kind, coalesce(e.data->>'target', '')::text AS target,
       ARRAY(SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(e.data->'classes') = 'array' THEN e.data->'classes' END))::text[] AS classes,
       e.ip
FROM audit_event e
LEFT JOIN agent_run r ON r.org_id = e.org_id
     AND r.id = CASE WHEN pg_input_is_valid(e.data->>'agent_run_id', 'uuid') THEN (e.data->>'agent_run_id')::uuid END
JOIN LATERAL (SELECT x.id FROM resource x WHERE x.org_id = e.org_id
              AND (x.name = e.target_id OR x.id = CASE WHEN pg_input_is_valid(e.target_id, 'uuid') THEN e.target_id::uuid END)
              ORDER BY x.name = e.target_id, x.id LIMIT 1) res ON true
WHERE e.org_id = @org_id::uuid AND e.action = 'session.deny' AND e.created_at >= @from_at AND e.created_at < @to_at
  AND e.data->>'reason' = ANY(@reasons::text[]) AND coalesce(e.actor_user_id, r.sponsor_user_id) IS NOT NULL
ORDER BY e.created_at DESC, e.id DESC
LIMIT @lim::bigint;

-- name: HistoryQueries :many
-- Query events of the kinds a type's query action decides (not tool calls
-- or file operations) on sessions of a resource of one of types; the user,
-- agent and run are those of the session.
SELECT q.id, q.t, coalesce(r.sponsor_user_id, s.user_id)::uuid AS user_id, r.agent_id, r.id AS run_id,
       s.resource_id::uuid AS resource_id, s.kind, q.text, q.db, q.classes, q.decision, s.client_ip
FROM query_event q
JOIN session s ON s.id = q.session_id AND s.org_id = q.org_id
JOIN resource res ON res.id = s.resource_id AND res.org_id = s.org_id
LEFT JOIN agent_run r ON r.id = s.agent_run_id AND r.org_id = s.org_id
WHERE q.org_id = @org_id AND q.created_at >= @from_at AND q.created_at < @to_at
  AND q.kind IN ('query', 'execute', 'command', 'request') AND res.type = ANY(@types::text[]) AND s.user_id IS NOT NULL
ORDER BY q.created_at DESC, q.id DESC
LIMIT @lim::bigint;
