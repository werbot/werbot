-- name: InsertAgent :one
-- Inserts nothing (no row) when the sponsor already has an agent of that name.
-- support: the sponsor is a temporary member, also an expired one, and the caller
-- rolls back.
INSERT INTO agent (org_id, sponsor_user_id, name, limits, created_by)
VALUES (@org_id, @sponsor_user_id, @name, @limits, @created_by)
ON CONFLICT (org_id, sponsor_user_id, name) DO NOTHING
RETURNING sqlc.embed(agent), EXISTS (SELECT 1 FROM membership m
    WHERE m.org_id = agent.org_id AND m.user_id = agent.sponsor_user_id AND m.support_request_id IS NOT NULL) AS support;

-- name: GetAgentByName :one
-- support: the sponsor is a temporary member, also an expired one.
SELECT sqlc.embed(a), EXISTS (SELECT 1 FROM membership m
    WHERE m.org_id = a.org_id AND m.user_id = a.sponsor_user_id AND m.support_request_id IS NOT NULL) AS support
FROM agent a
WHERE a.org_id = @org_id AND a.sponsor_user_id = @sponsor_user_id AND a.name = @name;

-- name: AgentGate :one
-- The agent's state for a new run. locked: an active lock of the agent, its
-- sponsor (agents_of_user or user) or all agents (agent_locked, no run).
-- support: the sponsor is a temporary member, also an expired one.
-- KEY SHARE is the lock the run's foreign key takes, taken before
-- LockRunSession: agent before cli_session, as a freeze locks them.
SELECT a.sponsor_user_id, a.status, a.limits,
    agent_locked(a.org_id, a.id, a.sponsor_user_id, NULL)::bool AS locked,
    EXISTS (SELECT 1 FROM membership m
        WHERE m.org_id = a.org_id AND m.user_id = a.sponsor_user_id AND m.support_request_id IS NOT NULL) AS support
FROM agent a
WHERE a.org_id = @org_id AND a.id = @agent_id
FOR KEY SHARE OF a;

-- name: LockRunSession :one
-- The live CLI session a new run is opened from, FOR SHARE: a revoke in
-- flight (its UPDATE) makes the run wait and then find the session revoked
-- (no row); a revoke after it waits for the run and ends it.
SELECT id FROM cli_session
WHERE org_id = @org_id AND id = @id AND revoked_at IS NULL AND expires_at > now()
FOR SHARE;

-- name: InsertRun :one
-- cli_session_id: the CLI session that opened the run (an MCP client's, or the
-- subject of a token exchange), NULL otherwise.
INSERT INTO agent_run (org_id, agent_id, sponsor_user_id, client, reason, status, max_actions, max_concurrent, cli_session_id, expires_at)
VALUES (@org_id, @agent_id, @sponsor_user_id, @client, @reason, 'running', @max_actions, @max_concurrent, sqlc.narg(cli_session_id)::uuid,
    now() + make_interval(secs => @max_duration_secs::float8))
RETURNING *;

-- name: RunGate :one
-- A run with its agent's status and limits. active: running and not expired. locked: an
-- active lock of the run, the agent, its sponsor (agents_of_user or user) or
-- all agents (agent_locked).
SELECT sqlc.embed(r), a.status AS agent_status, a.limits AS agent_limits,
    (r.status = 'running' AND r.expires_at > now())::bool AS active,
    agent_locked(r.org_id, a.id, a.sponsor_user_id, r.id)::bool AS locked
FROM agent_run r
JOIN agent a ON a.id = r.agent_id AND a.org_id = r.org_id
WHERE r.org_id = @org_id AND r.id = @id;

-- name: LockRun :one
SELECT * FROM agent_run WHERE org_id = @org_id AND id = @id FOR UPDATE;

-- name: EndRun :exec
UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = @end_reason
WHERE org_id = @org_id AND id = @id;

-- name: ResumeRun :exec
UPDATE agent_run SET status = 'running', denials_in_row = 0
WHERE org_id = @org_id AND id = @id;

-- name: ExpireRuns :many
-- Ends every running or paused run past expires_at, in all organizations.
UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'expired'
WHERE status <> 'ended' AND expires_at < now()
RETURNING org_id, id;

-- name: SnapshotAgents :many
SELECT id, sponsor_user_id, status FROM agent WHERE org_id = @org_id ORDER BY id;

-- name: BlockedRuns :many
-- Paused runs and runs ended within the last hour.
SELECT id FROM agent_run
WHERE org_id = @org_id AND (status = 'paused' OR (status = 'ended' AND ended_at > now() - interval '1 hour'))
ORDER BY id;

-- name: ActionGate :one
-- The run of a new action, locked: concurrent starts of one run (on any
-- replica) queue here, so the open-session count after it is exact. active and
-- locked are those of RunGate.
SELECT r.sponsor_user_id, r.actions, r.max_actions, r.max_concurrent, a.status AS agent_status,
    (r.status = 'running' AND r.expires_at > now())::bool AS active,
    agent_locked(r.org_id, a.id, a.sponsor_user_id, r.id)::bool AS locked
FROM agent_run r
JOIN agent a ON a.id = r.agent_id AND a.org_id = r.org_id
WHERE r.org_id = @org_id AND r.id = @id
FOR UPDATE OF r;

-- name: OpenRunSessions :one
SELECT count(*) FROM session WHERE org_id = @org_id AND agent_run_id = @run_id AND ended_at IS NULL;

-- name: CountAction :exec
-- An allowed command ends a series of denials; any other new session keeps it.
UPDATE agent_run SET actions = actions + 1,
    denials_in_row = CASE WHEN @command::bool THEN 0 ELSE denials_in_row END
WHERE org_id = @org_id AND id = @id;

-- name: DeniedWithin :one
-- Whether a denial of the run was counted in the last window_secs (index
-- audit_event_agent_run_idx). A denial of the gateway heartbeat is audited, not
-- counted; session.Deny gives it a key_fingerprint, which a counted one never has.
SELECT EXISTS (
    SELECT 1 FROM audit_event
    WHERE org_id = @org_id AND action = 'session.deny' AND data ? 'agent_run_id'
      AND data->>'agent_run_id' = @run_id::text AND NOT data ? 'key_fingerprint'
      AND created_at >= now() - make_interval(secs => @window_secs::float8)
);

-- name: SetDenials :exec
UPDATE agent_run SET denials_in_row = @denials_in_row, status = @status
WHERE org_id = @org_id AND id = @id;

-- name: ResourceIDByName :one
SELECT id FROM resource WHERE org_id = @org_id AND name = @name;

-- name: AlertNames :one
-- The agent name and sponsor login of a run, for agent_alert.
SELECT a.name AS agent, u.login AS sponsor
FROM agent_run r
JOIN agent a ON a.id = r.agent_id AND a.org_id = r.org_id
JOIN users u ON u.id = r.sponsor_user_id
WHERE r.org_id = @org_id AND r.id = @id;

-- name: AlertRecipients :many
-- The user ids and emails of the sponsor and of every owner and admin,
-- each once; a disabled member and support get none.
SELECT DISTINCT u.id AS user_id, u.email
FROM membership m
JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND (m.user_id = @sponsor_user_id OR m.role IN ('owner', 'admin')) AND m.disabled_at IS NULL
  AND m.support_request_id IS NULL
ORDER BY u.email;

-- name: ToolCallGate :one
-- The run of a new tool call, locked: concurrent calls of one run queue here,
-- so the call count of InsertToolCall after it is exact. active: running and
-- not expired.
SELECT (status = 'running' AND expires_at > now())::bool AS active
FROM agent_run WHERE org_id = @org_id AND id = @id
FOR UPDATE;

-- name: InsertToolCall :one
-- A running tool call while the run has fewer than max_calls; no row at the
-- limit. A statement after ToolCallGate: its snapshot sees the calls
-- committed while the gate waited for the run lock.
INSERT INTO agent_tool_call (org_id, run_id, tool, arguments, traceparent, source, status)
SELECT @org_id::uuid, @run_id::uuid, @tool::text, @arguments::jsonb, @traceparent::text, @source::text, 'running'
WHERE (SELECT count(*) FROM agent_tool_call WHERE org_id = @org_id::uuid AND run_id = @run_id::uuid) < @max_calls::bigint
RETURNING id;

-- name: ToolCallStatus :one
SELECT status FROM agent_tool_call
WHERE org_id = @org_id AND run_id = @run_id AND id = @id;

-- name: FinishToolCall :one
-- Ends a running tool call of the run; no row when the call is not the run's
-- or not running (re-checked on the latest row version, so two finishes
-- serialize and the second gets no row).
UPDATE agent_tool_call SET status = @status, ended_at = now()
WHERE org_id = @org_id AND run_id = @run_id AND id = @id AND status = 'running'
RETURNING id;

-- name: ListAgents :many
-- The agents of an organization with their sponsor's login and live runs, by
-- sponsor login and name; sponsor_user_id and id narrow the list.
SELECT sqlc.embed(a), u.login AS sponsor_login,
    (SELECT count(*) FROM agent_run r
     WHERE r.org_id = a.org_id AND r.agent_id = a.id AND r.status = 'running' AND r.expires_at > now())::int AS active_runs
FROM agent a
JOIN users u ON u.id = a.sponsor_user_id
WHERE a.org_id = @org_id
  AND (sqlc.narg(sponsor_user_id)::uuid IS NULL OR a.sponsor_user_id = sqlc.narg(sponsor_user_id)::uuid)
  AND (sqlc.narg(id)::uuid IS NULL OR a.id = sqlc.narg(id)::uuid)
ORDER BY u.login, a.name;

-- name: LockAgent :one
SELECT * FROM agent WHERE org_id = @org_id AND id = @id FOR UPDATE;

-- name: UpdateAgent :exec
UPDATE agent SET limits = @limits, status = @status WHERE org_id = @org_id AND id = @id;

-- name: DeleteAgent :exec
DELETE FROM agent WHERE org_id = @org_id AND id = @id;

-- name: ListRuns :many
-- Runs with their agent's name, newest first; id, sponsor_user_id, agent_id
-- and status (empty: any) narrow the list.
SELECT sqlc.embed(r), a.name AS agent_name
FROM agent_run r
JOIN agent a ON a.id = r.agent_id AND a.org_id = r.org_id
WHERE r.org_id = @org_id
  AND (sqlc.narg(id)::uuid IS NULL OR r.id = sqlc.narg(id)::uuid)
  AND (sqlc.narg(sponsor_user_id)::uuid IS NULL OR r.sponsor_user_id = sqlc.narg(sponsor_user_id)::uuid)
  AND (sqlc.narg(agent_id)::uuid IS NULL OR r.agent_id = sqlc.narg(agent_id)::uuid)
  AND (@status::text = '' OR r.status = @status::text)
ORDER BY r.started_at DESC, r.id DESC
LIMIT @row_limit::int OFFSET @row_offset::int;

-- name: RunToolCalls :many
SELECT id, tool, arguments, traceparent, status, started_at, ended_at
FROM agent_tool_call
WHERE org_id = @org_id AND run_id = @run_id
ORDER BY started_at, id
LIMIT 1000;

-- name: RunSessions :many
SELECT s.id, coalesce(r.name, '')::text AS resource_name, s.tool_call_id, coalesce(s.command, '')::text AS command,
    coalesce(s.classes, '{}')::text[] AS classes, s.exit_code, coalesce(s.end_reason, '')::text AS end_reason,
    s.output_sha256, s.started_at, s.ended_at
FROM session s
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.org_id = @org_id AND s.agent_run_id = @run_id
ORDER BY s.started_at, s.id
LIMIT 1000;

-- name: RunApprovals :many
SELECT a.id, a.kind, coalesce(r.name, '')::text AS resource_name, coalesce(a.command, '')::text AS command,
    coalesce(a.classes, '{}')::text[] AS classes, a.status, coalesce(u.login, '')::text AS decided_by_login,
    a.created_at, a.decided_at
FROM approval a
LEFT JOIN resource r ON r.id = a.resource_id AND r.org_id = a.org_id
LEFT JOIN users u ON u.id = a.decided_by
WHERE a.org_id = @org_id AND a.agent_run_id = @run_id
ORDER BY a.created_at, a.id
LIMIT 1000;

-- name: RunDenials :many
-- The session.deny events of a run: the resource by name when it still
-- exists in the organization, else as recorded.
SELECT coalesce(r.name, e.target_id)::text AS resource, e.data, e.created_at
FROM audit_event e
LEFT JOIN resource r ON r.org_id = e.org_id AND r.id::text = e.target_id
WHERE e.org_id = @org_id AND e.action = 'session.deny' AND e.data ? 'agent_run_id'
  AND e.data->>'agent_run_id' = @run_id::text
ORDER BY e.created_at, e.id
LIMIT 1000;

-- name: SessionRun :one
-- The latest run of a live MCP client session of an agent (not revoked, not
-- expired) with its agent's state as RunGate gives it; live: running and not
-- expired, paused: paused and not expired; sponsor_role: the run sponsor's
-- role, '' when no longer an enabled member or expired; support: the sponsor is a
-- temporary member. No row: no usable session or no run.
SELECT sqlc.embed(r), a.status AS agent_status, a.limits AS agent_limits,
    (r.status = 'running' AND r.expires_at > now())::bool AS live,
    (r.status = 'paused' AND r.expires_at > now())::bool AS paused,
    agent_locked(r.org_id, a.id, a.sponsor_user_id, r.id)::bool AS locked,
    coalesce(m.role, '')::text AS sponsor_role, (m.support_request_id IS NOT NULL)::bool AS support
FROM cli_session c
JOIN agent_run r ON r.org_id = c.org_id AND r.agent_id = c.agent_id AND r.id = (
    SELECT id FROM agent_run WHERE org_id = c.org_id AND cli_session_id = c.id
    ORDER BY started_at DESC, id DESC LIMIT 1)
JOIN agent a ON a.id = r.agent_id AND a.org_id = r.org_id
LEFT JOIN membership m ON m.org_id = r.org_id AND m.user_id = r.sponsor_user_id AND m.disabled_at IS NULL
    AND (m.expires_at IS NULL OR m.expires_at > now())
WHERE c.org_id = @org_id AND c.id = @id AND c.revoked_at IS NULL AND c.expires_at > now()
  AND c.agent_id IS NOT NULL AND c.client_id <> 'werbot-cli';

-- name: LockSessionAgent :one
-- The agent of the session of LockSession, FOR KEY SHARE (the lock a run's
-- foreign key takes) before it: agent before cli_session, as a freeze locks
-- them. No row: no such session or no agent.
SELECT a.id FROM cli_session c
JOIN agent a ON a.id = c.agent_id AND a.org_id = c.org_id
WHERE c.org_id = @org_id AND c.id = @id
FOR KEY SHARE OF a;

-- name: LockSession :one
-- The session of SessionRun, locked: concurrent first calls queue here, so
-- one run starts. NO KEY UPDATE keeps run inserts (FK share lock) free.
SELECT agent_id::uuid AS agent_id FROM cli_session
WHERE org_id = @org_id AND id = @id AND revoked_at IS NULL AND expires_at > now()
  AND agent_id IS NOT NULL AND client_id <> 'werbot-cli'
FOR NO KEY UPDATE;

-- name: EndSessionRuns :many
-- Ends every running or paused run opened by one of the CLI sessions
-- cli_session_ids, which the caller just revoked.
UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'cli_session_revoked'
WHERE cli_session_id = ANY(@cli_session_ids::uuid[]) AND status IN ('running', 'paused')
RETURNING org_id, id, cli_session_id::uuid AS cli_session_id;

-- name: EndSponsorRuns :many
-- Ends every running or paused run of a sponsor (deprovision).
UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = @end_reason::text
WHERE org_id = @org_id AND sponsor_user_id = @sponsor_user_id AND status IN ('running', 'paused')
RETURNING id;
