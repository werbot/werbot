-- +goose Up
-- support_emergency_access: whether the support can start an emergency access to the
-- organization without the approval of an owner.
ALTER TABLE org_setting ADD COLUMN support_emergency_access text NOT NULL DEFAULT 'allowed'
    CHECK (support_emergency_access IN ('allowed', 'disabled'));

-- +goose Down
ALTER TABLE org_setting DROP COLUMN support_emergency_access;
