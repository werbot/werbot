-- +goose Up
-- Enrolled SSH hosts of stage 23, their join tokens and renewal nonces.
CREATE TABLE host_join_token (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 63),
    -- SHA-256 of the token; the token itself is shown once
    token_hash bytea NOT NULL UNIQUE,
    labels jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(labels) = 'object'),
    -- grows only when a new host enrolls
    uses int NOT NULL DEFAULT 0,
    max_uses int CHECK (max_uses > 0),
    expires_at timestamptz,
    revoked_at timestamptz,
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (id, org_id)
);

CREATE TABLE ssh_host (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    hostname text NOT NULL,
    principals text[] NOT NULL CHECK (cardinality(principals) BETWEEN 1 AND 32),
    host_key text NOT NULL,
    host_key_fingerprint text NOT NULL,
    -- kept across renewals: revoking it revokes every certificate of the host
    cert_serial bigint NOT NULL CHECK (cert_serial > 0),
    cert_expires_at timestamptz NOT NULL,
    ca_generation int NOT NULL,
    last_renewed_at timestamptz NOT NULL DEFAULT now(),
    resource_id uuid,
    join_token_id uuid,
    revoked_at timestamptz,
    enrolled_at timestamptz NOT NULL DEFAULT now(),
    -- the cert_expires_at the last expiry notice was sent for
    expiry_notice_for timestamptz,
    UNIQUE (org_id, host_key_fingerprint),
    UNIQUE (org_id, cert_serial),
    UNIQUE (id, org_id),
    FOREIGN KEY (resource_id, org_id) REFERENCES resource(id, org_id) ON DELETE SET NULL (resource_id),
    FOREIGN KEY (join_token_id, org_id) REFERENCES host_join_token(id, org_id) ON DELETE SET NULL (join_token_id)
);
CREATE INDEX ssh_host_cert_expires_at ON ssh_host (cert_expires_at) WHERE revoked_at IS NULL;
-- Revoked serials are in the gateway snapshot.
CREATE TRIGGER ssh_host_changed AFTER UPDATE ON ssh_host
    FOR EACH ROW WHEN (OLD.revoked_at IS DISTINCT FROM NEW.revoked_at) EXECUTE FUNCTION werbot_notify_org_changed();

-- Single-use renewal nonces of a host, valid for 60 seconds.
CREATE TABLE host_renew_nonce (
    host_id uuid NOT NULL REFERENCES ssh_host(id) ON DELETE CASCADE,
    nonce bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (host_id, nonce)
);

-- +goose Down
DROP TABLE host_renew_nonce;
DROP TABLE ssh_host;
DROP TABLE host_join_token;
