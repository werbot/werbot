-- +goose Up
-- credential.kind gains basic and cookie (К1). The list is the full track
-- list (К12's keytab included), so migrations of the track apply in any order.
ALTER TABLE credential
    DROP CONSTRAINT credential_kind_check,
    ADD CONSTRAINT credential_kind_check CHECK (kind IN ('password', 'private_key', 'client_cert', 'api_key', 'headers', 'oauth_client_secret', 'ssh_ca',
        'basic', 'cookie', 'kubeconfig', 'aws_keys', 'gcp_sa_key', 'keytab'));

-- +goose Down
-- The CHECK keeps the track list: other track migrations may have added kinds.
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'werbot_system') AND to_regprocedure('werbot_org_rls(regclass)') IS NOT NULL THEN
        IF pg_has_role(session_user, 'werbot_system', 'SET') THEN
            EXECUTE 'SET LOCAL ROLE werbot_system';
        END IF;
    END IF;
END $$;
-- +goose StatementEnd
DELETE FROM credential WHERE kind IN ('basic', 'cookie');
