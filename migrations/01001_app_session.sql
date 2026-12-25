-- +goose Up
-- App sessions and one-time login codes of the https front (К1), the link
-- from a session to its app session, and the https front / http kind values.
CREATE TABLE app_session (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    user_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    gateway_id uuid NOT NULL,
    token_hash bytea NOT NULL UNIQUE CHECK (length(token_hash) = 32),
    user_session_id uuid NULL REFERENCES user_session(id) ON DELETE CASCADE,
    cli_session_id uuid NULL REFERENCES cli_session(id) ON DELETE CASCADE,
    agent_run_id uuid NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz NULL,
    UNIQUE (id, org_id),
    CHECK (num_nonnulls(user_session_id, cli_session_id) = 1),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource (id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (gateway_id, org_id) REFERENCES gateway (id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, user_id) REFERENCES membership (org_id, user_id) ON DELETE CASCADE,
    FOREIGN KEY (agent_run_id, org_id) REFERENCES agent_run (id, org_id) ON DELETE CASCADE
);
CREATE INDEX app_session_org_expires_idx ON app_session (org_id, expires_at);
CREATE INDEX app_session_user_idx ON app_session (user_id);
CREATE INDEX app_session_user_session_idx ON app_session (user_session_id) WHERE user_session_id IS NOT NULL;
CREATE INDEX app_session_cli_session_idx ON app_session (cli_session_id) WHERE cli_session_id IS NOT NULL;

CREATE TABLE app_login_code (
    code_hash bytea PRIMARY KEY CHECK (length(code_hash) = 32),
    state_hash bytea NOT NULL CHECK (length(state_hash) = 32),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    user_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    gateway_id uuid NOT NULL,
    user_session_id uuid NOT NULL REFERENCES user_session(id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    used_at timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource (id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (gateway_id, org_id) REFERENCES gateway (id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, user_id) REFERENCES membership (org_id, user_id) ON DELETE CASCADE
);
CREATE INDEX app_login_code_user_session_idx ON app_login_code (user_session_id);

ALTER TABLE session
    ADD COLUMN app_session_id uuid NULL,
    ADD FOREIGN KEY (app_session_id, org_id) REFERENCES app_session (id, org_id) ON DELETE SET NULL (app_session_id),
    DROP CONSTRAINT session_front_check,
    DROP CONSTRAINT session_kind_check,
    ADD CONSTRAINT session_front_check CHECK (front IN ('ssh', 'web', 'https')),
    ADD CONSTRAINT session_kind_check CHECK (kind IN ('terminal', 'exec', 'stream', 'datagram', 'http', 'desktop'));
CREATE INDEX session_app_session_idx ON session (app_session_id) WHERE app_session_id IS NOT NULL;

-- Row-level security comes from the shared pass of the isolation stage when
-- its function exists in this database.
-- +goose StatementBegin
DO $$ BEGIN
    IF to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        PERFORM werbot_org_rls('gateway_tls_cert');
        PERFORM werbot_org_rls('app_session');
        PERFORM werbot_org_rls('app_login_code');
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- The CHECKs keep the track lists: other track migrations may have added values.
-- DDL first, as the migrator; the DML runs last under the guarded role switch.
ALTER TABLE session DROP COLUMN app_session_id;
DROP TABLE app_login_code;
DROP TABLE app_session;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') AND to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        IF pg_has_role(session_user, 'werbot_system', 'SET') THEN
            EXECUTE 'SET LOCAL ROLE werbot_system';
        END IF;
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM session WHERE front = 'https' OR kind = 'http';
