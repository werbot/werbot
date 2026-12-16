-- +goose Up
-- The user CA joins the target and host CAs in org_ca (purpose 'user'), so
-- it can rotate like them; org_ssh_ca goes. A CA key (current or next) is
-- either sealed by secretbox (ciphertext, key_id) or held by a key store
-- (key_store, key_ref), never both. User CA key changes notify the
-- organization like host CA ones; a new user CA does not: the snapshot that
-- needs it creates it.
ALTER TABLE org_ca
    DROP CONSTRAINT org_ca_purpose_check,
    ADD CONSTRAINT org_ca_purpose_check CHECK (purpose IN ('user', 'target', 'host')),
    ALTER COLUMN ciphertext DROP NOT NULL,
    ALTER COLUMN key_id DROP NOT NULL,
    ADD COLUMN key_store text,
    ADD COLUMN key_ref text,
    ADD COLUMN next_key_store text,
    ADD COLUMN next_key_ref text,
    DROP CONSTRAINT org_ca_check2,
    ADD CONSTRAINT org_ca_key_material CHECK (num_nonnulls(ciphertext, key_ref) = 1
        AND (ciphertext IS NULL) = (key_id IS NULL) AND (key_ref IS NULL) = (key_store IS NULL)),
    ADD CONSTRAINT org_ca_next_material CHECK ((next_ciphertext IS NULL) = (next_key_id IS NULL)
        AND (next_key_ref IS NULL) = (next_key_store IS NULL) AND num_nonnulls(next_ciphertext, next_key_ref) <= 1
        AND (next_public_key IS NULL) = (num_nonnulls(next_ciphertext, next_key_ref) = 0));
INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key, created_at)
    SELECT org_id, 'user', ciphertext, key_id, public_key, created_at FROM org_ssh_ca;
DROP TABLE org_ssh_ca;
DROP TRIGGER org_ca_changed_update ON org_ca;
CREATE TRIGGER org_ca_changed_update AFTER UPDATE ON org_ca
    FOR EACH ROW WHEN (NEW.purpose IN ('host', 'user') AND (OLD.public_key IS DISTINCT FROM NEW.public_key
        OR OLD.next_public_key IS DISTINCT FROM NEW.next_public_key))
    EXECUTE FUNCTION werbot_notify_org_changed();

-- +goose Down
-- org_ssh_ca holds one sealed key per organization: down needs every key
-- built in and no user CA rotation in progress.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM org_ca WHERE key_ref IS NOT NULL OR next_key_ref IS NOT NULL) THEN
        RAISE EXCEPTION 'org_ca: keys are in a key store; rotate them back to built-in keys before downgrade';
    END IF;
    IF EXISTS (SELECT 1 FROM org_ca WHERE purpose = 'user' AND rotation_state = 'rotating') THEN
        RAISE EXCEPTION 'org_ca: finish the user CA rotation before downgrade';
    END IF;
END;
$$;
-- +goose StatementEnd
CREATE TABLE org_ssh_ca (
    org_id uuid PRIMARY KEY REFERENCES organization(id) ON DELETE CASCADE,
    ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    public_key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO org_ssh_ca (org_id, ciphertext, key_id, public_key, created_at)
    SELECT org_id, ciphertext, key_id, public_key, created_at FROM org_ca WHERE purpose = 'user';
DELETE FROM org_ca WHERE purpose = 'user';
DROP TRIGGER org_ca_changed_update ON org_ca;
CREATE TRIGGER org_ca_changed_update AFTER UPDATE ON org_ca
    FOR EACH ROW WHEN (NEW.purpose = 'host' AND (OLD.public_key IS DISTINCT FROM NEW.public_key
        OR OLD.next_public_key IS DISTINCT FROM NEW.next_public_key))
    EXECUTE FUNCTION werbot_notify_org_changed();
ALTER TABLE org_ca
    DROP CONSTRAINT org_ca_next_material,
    DROP CONSTRAINT org_ca_key_material,
    DROP COLUMN next_key_ref,
    DROP COLUMN next_key_store,
    DROP COLUMN key_ref,
    DROP COLUMN key_store,
    ALTER COLUMN key_id SET NOT NULL,
    ALTER COLUMN ciphertext SET NOT NULL,
    ADD CONSTRAINT org_ca_check2 CHECK ((next_ciphertext IS NULL) = (next_public_key IS NULL)
        AND (next_key_id IS NULL) = (next_public_key IS NULL)),
    DROP CONSTRAINT org_ca_purpose_check,
    ADD CONSTRAINT org_ca_purpose_check CHECK (purpose IN ('target', 'host'));
