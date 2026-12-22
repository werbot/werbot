-- +goose Up
-- usage_daily: which people and agents were active in an organization, one row
-- per subject and UTC day. internal/usage writes it with the audit event of
-- the action and usage.prune deletes it after 400 days. subject_id has no
-- foreign key: somebody who left still counts for the days before.
CREATE TABLE usage_daily (
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    day date NOT NULL,
    kind text NOT NULL CHECK (kind IN ('human', 'agent')),
    subject_id uuid NOT NULL,
    PRIMARY KEY (org_id, day, kind, subject_id)
);
CREATE INDEX usage_daily_day_idx ON usage_daily (day);
SELECT werbot_org_rls('usage_daily');

-- The last 30 days, so that an upgrade does not start from zero. An instance
-- admin who acted in an organization without being its member is left out;
-- somebody who is no longer a member stays. What an agent did with its run
-- token names the sponsor, who did nothing, and is left out: the start of the
-- run and of its sessions, its end by the agent (a person who ends it leaves
-- another reason), its access requests and their break-glass grants. The run
-- counts below. A person who approves such a request counts by the approval.
-- The ids of sessions and approvals are compared as text, so a value that is
-- no uuid only finds no row. werbot_owner has no policy on these tables: the
-- rows are read and written as werbot_system.
SET LOCAL ROLE werbot_system;
INSERT INTO usage_daily (org_id, day, kind, subject_id)
SELECT DISTINCT e.org_id, (e.created_at AT TIME ZONE 'UTC')::date, 'human', e.actor_user_id
FROM audit_event e
WHERE e.org_id IS NOT NULL AND e.actor_kind = 'user' AND e.actor_user_id IS NOT NULL
  AND e.created_at >= now() - interval '30 days'
  AND e.action NOT IN ('auth.mfa.fail', 'auth.password_reset_request', 'auth.password_reset', 'agent.run.start')
  AND NOT EXISTS (SELECT 1 FROM session s WHERE e.action = 'session.start' AND s.id::text = e.data->>'session_id'
                  AND s.org_id = e.org_id AND s.agent_run_id IS NOT NULL)
  AND (e.action <> 'agent.run.end' OR e.data->>'reason' IS DISTINCT FROM 'client_exit')
  AND NOT EXISTS (SELECT 1 FROM approval a
                  WHERE e.action IN ('access.request.create', 'access.request.cancel', 'access.break_glass', 'access.grant.create')
                  AND a.id::text = coalesce(e.data->>'approval_id', e.target_id)
                  AND a.org_id = e.org_id AND a.agent_run_id IS NOT NULL)
  AND (EXISTS (SELECT 1 FROM membership m WHERE m.org_id = e.org_id AND m.user_id = e.actor_user_id)
       OR NOT EXISTS (SELECT 1 FROM users u WHERE u.id = e.actor_user_id AND u.instance_admin));
INSERT INTO usage_daily (org_id, day, kind, subject_id)
SELECT DISTINCT org_id, (started_at AT TIME ZONE 'UTC')::date, 'agent', agent_id
FROM agent_run
WHERE started_at >= now() - interval '30 days';
SET LOCAL ROLE werbot_owner;

-- +goose Down
DROP TABLE usage_daily;
