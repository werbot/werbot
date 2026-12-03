-- +goose Up
-- A plan approval covers a list of steps of one agent run; each step keeps the
-- SHA-256 of its canonical text and the decision the policy gave at plan time.
ALTER TABLE approval DROP CONSTRAINT approval_kind_check,
    ADD CONSTRAINT approval_kind_check CHECK (kind IN ('access', 'command', 'plan'));

CREATE TABLE approval_plan_step (
    approval_id uuid NOT NULL,
    idx int NOT NULL CHECK (idx BETWEEN 0 AND 49),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    resource_id uuid NOT NULL,
    text text NOT NULL,
    sha256 bytea NOT NULL CHECK (length(sha256) = 32),
    classes text[] NOT NULL,
    decision text NOT NULL CHECK (decision IN ('allow', 'approval', 'deny')),
    PRIMARY KEY (approval_id, idx),
    FOREIGN KEY (approval_id, org_id) REFERENCES approval(id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (resource_id, org_id) REFERENCES resource(id, org_id) ON DELETE CASCADE
);
CREATE INDEX approval_plan_step_match ON approval_plan_step (org_id, resource_id, sha256);

-- 'server': recorded in process by the remote MCP endpoint, not reported by a client.
ALTER TABLE agent_tool_call ADD COLUMN source text NOT NULL DEFAULT 'client' CHECK (source IN ('client', 'server'));

-- +goose Down
ALTER TABLE agent_tool_call DROP COLUMN source;
DROP TABLE approval_plan_step;
DELETE FROM approval WHERE kind = 'plan';
ALTER TABLE approval DROP CONSTRAINT approval_kind_check,
    ADD CONSTRAINT approval_kind_check CHECK (kind IN ('access', 'command'));
