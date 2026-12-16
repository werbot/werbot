-- +goose Up
-- The installation: one row, inserted here once. Its id is the audience of an
-- Enterprise license; active_users, active_agents and usage_at are the last
-- usage count. Installation-level tables (no org_id), like server_instance.
CREATE TABLE installation (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    created_at timestamptz NOT NULL DEFAULT now(),
    active_users int NOT NULL DEFAULT 0,
    active_agents int NOT NULL DEFAULT 0,
    usage_at timestamptz NULL
);
CREATE UNIQUE INDEX installation_singleton ON installation ((true));
INSERT INTO installation DEFAULT VALUES;

-- The uploaded license: at most one row. payload holds the exact signed bytes;
-- a row whose signature, kid or audience does not verify counts as no license.
CREATE TABLE license (
    id text PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 128),
    payload bytea NOT NULL,
    signature bytea NOT NULL CHECK (length(signature) = 64),
    kid text NOT NULL,
    state text NOT NULL CHECK (state IN ('valid', 'warning', 'grace', 'expired')),
    notified_at timestamptz NULL,
    over_limit_notified_at timestamptz NULL,
    uploaded_by uuid NULL REFERENCES users (id) ON DELETE SET NULL,
    uploaded_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX license_singleton ON license ((true));

-- +goose Down
DROP TABLE license;
DROP TABLE installation;
