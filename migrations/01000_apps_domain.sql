-- +goose Up
-- Connectors track (К1): the pool's apps domain (<slug>.<apps_domain>) and
-- the wildcard certificate the gateway serves for it.
ALTER TABLE gateway
    ADD COLUMN apps_domain text NOT NULL DEFAULT ''
        CHECK (apps_domain = '' OR (length(apps_domain) <= 253
            AND apps_domain ~ '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$'));

CREATE TABLE gateway_tls_cert (
    gateway_id uuid PRIMARY KEY,
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    cert_pem text NOT NULL,
    key_ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    not_after timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (gateway_id, org_id) REFERENCES gateway (id, org_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE gateway_tls_cert;
ALTER TABLE gateway DROP COLUMN apps_domain;
