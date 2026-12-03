-- name: PlanRun :one
-- The run of agent_id a plan is proposed for; live: running and not expired.
SELECT expires_at, (status = 'running' AND expires_at > now())::bool AS live
FROM agent_run WHERE id = @id AND org_id = @org_id AND agent_id = @agent_id;

-- name: ResourcesByName :many
SELECT id, name, type FROM resource WHERE org_id = @org_id AND name = ANY(@names::text[]);

-- name: CreatePlanStep :exec
INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
VALUES (@approval_id, @idx, @org_id, @resource_id, @text, @step_sha, @classes, @decision);

-- name: ListPlanSteps :many
-- The steps of the plans approval_ids, in order, with their resource names.
SELECT s.approval_id, s.idx, s.resource_id, r.name AS resource_name, s.text, s.sha256 AS step_sha, s.classes, s.decision
FROM approval_plan_step s
JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.org_id = @org_id AND s.approval_id = ANY(@approval_ids::uuid[])
ORDER BY s.approval_id, s.idx;

-- name: MatchPlanStep :one
-- The latest approved, unexpired plan of the run (only approval_id when
-- set) with a step on the resource for the same text that needed an
-- approval. A step the policy denied is never matched.
SELECT a.id, a.expires_at
FROM approval a
JOIN approval_plan_step s ON s.approval_id = a.id AND s.org_id = a.org_id
WHERE a.org_id = @org_id AND s.org_id = @org_id AND a.kind = 'plan' AND a.status = 'approved'
  AND a.agent_run_id = @agent_run_id AND a.expires_at > now()
  AND (sqlc.narg(approval_id)::uuid IS NULL OR a.id = sqlc.narg(approval_id)::uuid)
  AND s.resource_id = @resource_id AND s.sha256 = @step_sha AND s.decision = 'approval'
ORDER BY a.decided_at DESC, a.id DESC
LIMIT 1;
