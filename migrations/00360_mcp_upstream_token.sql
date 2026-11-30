-- +goose Up
-- OAuth tokens of a member at the authorization server of an mcp resource
-- (stage 22). Tokens are sealed with secretbox; a refresh goes only to the
-- stored issuer with the client_id that obtained them, under the row lock.
CREATE TABLE mcp_upstream_token (
    org_id uuid NOT NULL,
    user_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    client_id text NOT NULL,
    issuer text NOT NULL,
    access_ciphertext bytea NOT NULL,
    refresh_ciphertext bytea,
    key_id text NOT NULL,
    expires_at timestamptz NOT NULL,
    scopes text[] NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, resource_id),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource(id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, user_id) REFERENCES membership(org_id, user_id) ON DELETE CASCADE
);
CREATE INDEX mcp_upstream_token_resource ON mcp_upstream_token (resource_id);

-- +goose Down
DROP TABLE mcp_upstream_token;
