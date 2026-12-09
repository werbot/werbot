-- The workload CA of an organization (stage 34): a P-256 CA whose key is
-- sealed by secretbox; it signs the client certificates of the pool gateways.
-- IF NOT EXISTS: the connector track's 01141_workload_ca may have created it.

-- +goose Up
CREATE TABLE IF NOT EXISTS workload_ca (
    org_id uuid PRIMARY KEY REFERENCES organization(id) ON DELETE CASCADE,
    cert_pem text NOT NULL,
    ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
-- The table stays while 01141_workload_ca is applied: it is its user too.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 1141 AND is_applied) THEN
        DROP TABLE IF EXISTS workload_ca;
    END IF;
END;
$$;
-- +goose StatementEnd
