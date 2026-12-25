-- name: OpenParentSession :one
-- An open session of the instance, user and resource that is no child itself;
-- one with a terminate request is no longer open to children.
-- The lock orders a child's start against the end of its parent.
SELECT front, transport, client_ip, agent_run_id
FROM session
WHERE id = @id AND org_id = @org_id AND gateway_instance_id = @instance_id::uuid
  AND user_id = @user_id::uuid AND resource_id = @resource_id::uuid
  AND ended_at IS NULL AND terminate_requested_at IS NULL AND parent_id IS NULL
FOR SHARE;
