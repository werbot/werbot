-- name: LockReportedResource :one
-- The resource row of a tool report, locked first: reports of one resource
-- run one at a time, so a new tool is inserted once and a change is audited
-- once. FOR NO KEY UPDATE stays compatible with foreign-key KEY SHARE locks.
-- No row when the pool does not serve the resource.
SELECT type FROM resource WHERE id = @id AND org_id = @org_id AND gateway_id = @gateway_id FOR NO KEY UPDATE;

-- name: ResourceToolPins :many
SELECT tool, hash, status FROM mcp_tool_pin WHERE resource_id = @resource_id AND org_id = @org_id FOR UPDATE;

-- name: InsertToolPin :exec
INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, description, input_schema, read_only_hint, status)
VALUES (@org_id, @resource_id, @tool, @hash, @description, @input_schema, @read_only_hint, 'approved');

-- name: BlockChangedToolPin :exec
-- A changed tool keeps its new version blocked until an admin decides. The
-- decision of an admin who blocked an earlier version stays: without one, the
-- version before the change was approved (changedSinceApproval). The times are those
-- of the writes, which wait for each other, not of the transactions: toolPin
-- compares them.
UPDATE mcp_tool_pin
SET hash = @hash, description = @description, input_schema = @input_schema, read_only_hint = @read_only_hint,
    status = 'blocked', changed_at = clock_timestamp(),
    decided_by = CASE status WHEN 'blocked' THEN decided_by END,
    decided_at = CASE status WHEN 'blocked' THEN decided_at END
WHERE resource_id = @resource_id AND org_id = @org_id AND tool = @tool;

-- name: ListToolPins :many
SELECT * FROM mcp_tool_pin WHERE resource_id = @resource_id AND org_id = @org_id ORDER BY tool;

-- name: GetToolPinForUpdate :one
SELECT * FROM mcp_tool_pin WHERE resource_id = @resource_id AND org_id = @org_id AND tool = @tool FOR UPDATE;

-- name: DecideToolPin :one
UPDATE mcp_tool_pin SET status = @status, decided_by = @decided_by, decided_at = clock_timestamp()
WHERE resource_id = @resource_id AND org_id = @org_id AND tool = @tool
RETURNING *;

-- name: PoolToolPins :many
-- The pins of the mcp resources the pool serves, for its snapshot.
SELECT p.resource_id, p.tool, p.hash, p.status
FROM mcp_tool_pin p JOIN resource r ON r.id = p.resource_id AND r.org_id = p.org_id
WHERE p.org_id = @org_id AND r.gateway_id = @gateway_id
ORDER BY p.resource_id, p.tool;

-- name: ApprovedToolPins :many
SELECT * FROM mcp_tool_pin WHERE org_id = @org_id AND status = 'approved' ORDER BY resource_id, tool;
