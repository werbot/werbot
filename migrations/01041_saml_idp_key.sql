-- +goose Up
-- Connectors track (К3): the SAML IdP signing key of an organization (private
-- keys are sealed) and the next key of a rotation.
CREATE TABLE saml_idp_key (
    org_id uuid PRIMARY KEY REFERENCES organization(id) ON DELETE CASCADE,
    cert_pem text NOT NULL,
    key_ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    next_cert_pem text NULL,
    next_key_ciphertext bytea NULL,
    next_key_id text NULL,
    rotated_at timestamptz NULL,
    CHECK (num_nulls(next_cert_pem, next_key_ciphertext, next_key_id) IN (0, 3))
);

-- Row-level security comes from the shared pass of the isolation stage when
-- its function exists in this database.
-- +goose StatementBegin
DO $$ BEGIN
    IF to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        PERFORM werbot_org_rls('saml_idp_key');
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE saml_idp_key;
