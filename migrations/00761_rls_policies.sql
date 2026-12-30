-- +goose Up
-- Row-level security on every table of phases 1–4 (stage 42). Runs as
-- werbot_owner after 00760; the helper functions come from there. Classes
-- (migrations/rls_catalog_test.go checks them against the catalog):
--   org        every table and partition with org_id, except the four below;
--   user       users (id), user_ssh_key, webauthn_credential, totp_secret,
--              mfa_recovery_code;
--   special    organization (org_self), one_time_token (organization or the
--              user's own row without an organization);
--   system     oauth_auth_request, oauth_device_code, host_renew_nonce;
--   exempt     installation tables: werbot_app reads, werbot_system writes;
--              river_* stays without RLS (the River library writes it).
-- +goose StatementBegin
DO $$
DECLARE
    t regclass;
BEGIN
    FOR t IN
        SELECT c.oid::regclass FROM pg_class c
        JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'org_id' AND NOT a.attisdropped
        WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
          AND c.relname NOT IN ('one_time_token', 'oauth_auth_request', 'oauth_device_code', 'oauth_signing_key')
    LOOP
        PERFORM werbot_org_rls(t);
    END LOOP;
END $$;
-- +goose StatementEnd

SELECT werbot_user_rls('users', 'id'), werbot_user_rls('user_ssh_key'), werbot_user_rls('webauthn_credential'),
    werbot_user_rls('totp_secret'), werbot_user_rls('mfa_recovery_code');

SELECT werbot_system_rls('oauth_auth_request'), werbot_system_rls('oauth_device_code'),
    werbot_system_rls('host_renew_nonce'), werbot_system_rls('one_time_token');

-- An invitation carries its organization; an account deletion or password
-- reset token has none and belongs to its user.
CREATE POLICY org_isolation ON one_time_token TO werbot_app
    USING (org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid
        OR (org_id IS NULL AND user_id = NULLIF(current_setting('werbot.user_id', true), '')::uuid))
    WITH CHECK (org_id = NULLIF(current_setting('werbot.org_id', true), '')::uuid
        OR (org_id IS NULL AND user_id = NULLIF(current_setting('werbot.user_id', true), '')::uuid));

ALTER TABLE organization ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY;
CREATE POLICY org_self ON organization TO werbot_app
    USING (id = NULLIF(current_setting('werbot.org_id', true), '')::uuid)
    WITH CHECK (id = NULLIF(current_setting('werbot.org_id', true), '')::uuid);
CREATE POLICY system_all ON organization TO werbot_system USING (true) WITH CHECK (true);

-- +goose StatementBegin
DO $$
DECLARE
    t regclass;
BEGIN
    FOR t IN
        SELECT c.oid::regclass FROM pg_class c
        WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
          AND (c.relname IN ('installation', 'license', 'ca_key', 'oauth_signing_key', 'signing_key', 'server_instance',
                             'ip_blocklist', 'geoip_db', 'rate_limit', 'oauth_client_metadata')
               OR c.relname LIKE 'goose\_db\_version%')
    LOOP
        EXECUTE format('REVOKE INSERT, UPDATE, DELETE ON %s FROM werbot_app', t);
    END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
    t regclass;
BEGIN
    FOR t IN
        SELECT c.oid::regclass FROM pg_class c
        WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
          AND (c.relname IN ('installation', 'license', 'ca_key', 'oauth_signing_key', 'signing_key', 'server_instance',
                             'ip_blocklist', 'geoip_db', 'rate_limit', 'oauth_client_metadata')
               OR c.relname LIKE 'goose\_db\_version%')
    LOOP
        EXECUTE format('GRANT INSERT, UPDATE, DELETE ON %s TO werbot_app', t);
    END LOOP;
    -- ee_* tables keep their row-level security: the module migrations own
    -- it (their own Down turns it off).
    FOR t IN
        SELECT c.oid::regclass FROM pg_class c
        WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND c.relrowsecurity
          AND c.relname NOT LIKE 'ee\_%'
    LOOP
        PERFORM werbot_rls_off(t);
    END LOOP;
END $$;
-- +goose StatementEnd
