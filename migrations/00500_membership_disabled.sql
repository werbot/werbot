-- +goose Up
-- A disabled membership (SCIM, SSF or an IdP recheck) keeps its row, role and
-- teams but lets the user in nowhere; disabled_reason names the source and is
-- set exactly when disabled_at is. The membership_org_changed trigger already
-- notifies werbot_org_changed on the UPDATE.
ALTER TABLE membership ADD COLUMN disabled_at timestamptz NULL, ADD COLUMN disabled_reason text NULL,
    ADD CONSTRAINT membership_disabled_reason CHECK ((disabled_at IS NULL) = (disabled_reason IS NULL));

-- +goose Down
ALTER TABLE membership DROP CONSTRAINT membership_disabled_reason, DROP COLUMN disabled_reason, DROP COLUMN disabled_at;
