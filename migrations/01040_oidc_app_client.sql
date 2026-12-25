-- +goose Up
-- Connectors track (К3): the confidential OIDC client of an application
-- resource (the secret is sealed), the authorization request kind app and the
-- nonce its ID token returns.
CREATE TABLE oidc_app_client (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    resource_id uuid NOT NULL UNIQUE,
    client_id text NOT NULL UNIQUE,
    secret_ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    redirect_uris text[] NOT NULL CHECK (cardinality(redirect_uris) BETWEEN 1 AND 10),
    pkce boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    rotated_at timestamptz NULL,
    UNIQUE (id, org_id),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource (id, org_id) ON DELETE CASCADE
);

-- The CHECK is the full track list, so migrations of the track apply in any
-- order.
ALTER TABLE oauth_auth_request
    DROP CONSTRAINT oauth_auth_request_client_kind_check,
    ADD CONSTRAINT oauth_auth_request_client_kind_check CHECK (client_kind IN ('cli', 'cimd', 'app')),
    ADD COLUMN nonce text NULL;

-- Row-level security comes from the shared pass of the isolation stage when
-- its function exists in this database.
-- +goose StatementBegin
DO $$ BEGIN
    IF to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        PERFORM werbot_org_rls('oidc_app_client');
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- The CHECK keeps the track list: other track migrations may rely on it.
-- DDL first, as the migrator; the DML runs last under the guarded role switch.
ALTER TABLE oauth_auth_request DROP COLUMN nonce;
DROP TABLE oidc_app_client;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') AND to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        IF pg_has_role(session_user, 'werbot_system', 'SET') THEN
            EXECUTE 'SET LOCAL ROLE werbot_system';
        END IF;
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM oauth_auth_request WHERE client_kind = 'app';
