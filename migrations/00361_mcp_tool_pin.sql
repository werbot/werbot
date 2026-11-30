-- +goose Up
-- The pinned version of each tool of an mcp resource (stage 22): a tool seen
-- for the first time is approved; a changed hash blocks it until an admin
-- decides. Gateways get the pins in their snapshot.
CREATE TABLE mcp_tool_pin (
    org_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    tool text NOT NULL CHECK (tool ~ '^[A-Za-z0-9_.-]{1,128}$'),
    -- SHA-256 of the description, the canonical input schema and, with
    -- trust_annotations, the canonical annotations
    hash bytea NOT NULL CHECK (length(hash) = 32),
    description text NOT NULL DEFAULT '',
    input_schema jsonb NOT NULL DEFAULT '{}',
    read_only_hint bool NOT NULL DEFAULT false,
    status text NOT NULL CHECK (status IN ('approved', 'blocked')),
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    changed_at timestamptz,
    decided_by uuid REFERENCES users(id) ON DELETE SET NULL,
    decided_at timestamptz,
    PRIMARY KEY (resource_id, tool),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource(id, org_id) ON DELETE CASCADE
);
CREATE TRIGGER mcp_tool_pin_org_changed AFTER INSERT OR UPDATE OR DELETE ON mcp_tool_pin
    FOR EACH ROW EXECUTE FUNCTION werbot_notify_org_changed();

-- +goose Down
DROP TABLE mcp_tool_pin;
