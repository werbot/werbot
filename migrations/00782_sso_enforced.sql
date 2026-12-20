-- +goose Up
-- sso_enforced: members other than owners sign in to the organization only
-- through its identity provider. org_hint: the organization (name or id) a
-- CLI sign-in asked for, '' for none.
ALTER TABLE org_setting ADD COLUMN sso_enforced boolean NOT NULL DEFAULT false;
ALTER TABLE oauth_auth_request ADD COLUMN org_hint text NOT NULL DEFAULT '' CHECK (octet_length(org_hint) <= 128);
ALTER TABLE oauth_device_code ADD COLUMN org_hint text NOT NULL DEFAULT '' CHECK (octet_length(org_hint) <= 128);

-- +goose Down
ALTER TABLE oauth_device_code DROP COLUMN org_hint;
ALTER TABLE oauth_auth_request DROP COLUMN org_hint;
ALTER TABLE org_setting DROP COLUMN sso_enforced;
