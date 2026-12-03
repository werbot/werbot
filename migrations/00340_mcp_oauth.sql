-- +goose Up
-- Remote MCP: client metadata documents cached per installation, the resource
-- and client kind of an authorization request, and the link from a run to the
-- client session that opened it. An MCP client session is a cli_session with
-- agent_id set and client_id other than 'werbot-cli'; every reference stays
-- inside one organization.
CREATE TABLE oauth_client_metadata (
    client_id text PRIMARY KEY,
    -- NULL: the last fetch failed
    document jsonb,
    fetched_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    error text
);
CREATE INDEX oauth_client_metadata_expires_at ON oauth_client_metadata (expires_at);

ALTER TABLE oauth_auth_request
    ADD COLUMN resource text,
    ADD COLUMN client_kind text NOT NULL DEFAULT 'cli' CHECK (client_kind IN ('cli', 'cimd')),
    ADD COLUMN agent_id uuid,
    ADD FOREIGN KEY (agent_id, org_id) REFERENCES agent(id, org_id) ON DELETE CASCADE;

ALTER TABLE cli_session ADD CONSTRAINT cli_session_id_org_key UNIQUE (id, org_id);

-- A deleted session keeps the run; only the link goes.
ALTER TABLE agent_run
    ADD COLUMN cli_session_id uuid,
    ADD FOREIGN KEY (cli_session_id, org_id) REFERENCES cli_session(id, org_id) ON DELETE SET NULL (cli_session_id);
CREATE INDEX agent_run_cli_session ON agent_run (cli_session_id, started_at DESC) WHERE cli_session_id IS NOT NULL;

ALTER TABLE org_setting ADD COLUMN mcp_allowed_client_domains text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE org_setting DROP COLUMN mcp_allowed_client_domains;
DROP INDEX agent_run_cli_session;
ALTER TABLE agent_run DROP COLUMN cli_session_id;
ALTER TABLE cli_session DROP CONSTRAINT cli_session_id_org_key;
ALTER TABLE oauth_auth_request DROP COLUMN agent_id, DROP COLUMN client_kind, DROP COLUMN resource;
DROP TABLE oauth_client_metadata;
