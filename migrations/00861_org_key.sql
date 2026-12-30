-- +goose Up
-- org_key: the data key of an organization, wrapped with the key of the
-- installation (WERBOT_SECRET_KEY); internal/orglife/orgkey writes and reads
-- it. It is the only copy: without the row every value sealed with the key of
-- the organization is lost.
CREATE TABLE org_key (
    org_id uuid PRIMARY KEY REFERENCES organization (id) ON DELETE CASCADE,
    wrapped bytea NOT NULL,
    wrap_key_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
SELECT werbot_org_rls('org_key');
-- Only the purge and the deletion of the organization delete a key: a lost row
-- looks like an organization that never had one.
REVOKE DELETE ON org_key FROM werbot_app;

-- resealed_key_id: the installation key under which the stored secrets were
-- last moved to the organization keys.
ALTER TABLE installation ADD COLUMN resealed_key_id text NULL;

-- +goose Down
-- The lock waits for a server that is storing a key and stops the next one.
LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM org_key) THEN
        RAISE EXCEPTION 'org_key: organization keys exist; downgrade is not supported';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
ALTER TABLE installation DROP COLUMN resealed_key_id;
DROP TABLE org_key;
