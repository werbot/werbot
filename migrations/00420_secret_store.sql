-- +goose Up
-- An organization's external secret store (stage 25). Login material of the
-- approle and token methods is sealed by secretbox; the other methods hold
-- none. Only gateways of the pools in pool_ids may use the store.
CREATE TABLE secret_store (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name ~ '^[a-z0-9-]{1,63}$'),
    kind text NOT NULL CHECK (kind IN ('vault')),
    address text NOT NULL CHECK (length(address) BETWEEN 1 AND 2048),
    namespace text NOT NULL DEFAULT '',
    ca_pem text NOT NULL DEFAULT '',
    kv_mounts jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(kv_mounts) = 'object'),
    auth_method text NOT NULL CHECK (auth_method IN ('jwt', 'kubernetes', 'approle', 'token')),
    auth_config jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(auth_config) = 'object'),
    auth_secret_ciphertext bytea NULL,
    key_id text NULL,
    pool_ids uuid[] NOT NULL DEFAULT '{}',
    created_by uuid NULL REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, name),
    UNIQUE (id, org_id),
    CHECK ((auth_secret_ciphertext IS NULL) = (key_id IS NULL)),
    CHECK ((auth_method IN ('approle', 'token')) = (auth_secret_ciphertext IS NOT NULL))
);
CREATE TRIGGER secret_store_org_changed AFTER INSERT OR UPDATE OR DELETE ON secret_store
    FOR EACH ROW EXECUTE FUNCTION werbot_notify_org_changed();

-- +goose Down
DROP TRIGGER secret_store_org_changed ON secret_store;
DROP TABLE secret_store;
