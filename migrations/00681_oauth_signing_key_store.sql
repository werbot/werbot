-- +goose Up
-- The OAuth signing key may live in a key store (key_store, key_ref, with
-- the organization whose store holds it; that organization cannot be
-- deleted while it does) and rotates like the org CAs: the next key
-- (built-in or in a store) signs once the rotation settles, both verify.
-- crypto_ciphertext seals the op.Config.CryptoKey (32 bytes): set once at
-- bootstrap and never rotated, so authorization codes survive a rotation.
ALTER TABLE oauth_signing_key
    ALTER COLUMN ciphertext DROP NOT NULL,
    ALTER COLUMN key_id DROP NOT NULL,
    ADD COLUMN generation int NOT NULL DEFAULT 1,
    ADD COLUMN key_store text,
    ADD COLUMN key_ref text,
    ADD COLUMN org_id uuid REFERENCES organization(id) ON DELETE RESTRICT,
    ADD COLUMN next_ciphertext bytea,
    ADD COLUMN next_key_id text,
    ADD COLUMN next_public_jwk jsonb,
    ADD COLUMN next_key_store text,
    ADD COLUMN next_key_ref text,
    ADD COLUMN rotation_state text NOT NULL DEFAULT 'standby' CHECK (rotation_state IN ('standby', 'rotating')),
    ADD COLUMN rotation_started_at timestamptz,
    ADD COLUMN crypto_ciphertext bytea,
    ADD COLUMN crypto_key_id text,
    ADD CONSTRAINT oauth_key_material CHECK (num_nonnulls(ciphertext, key_ref) = 1
        AND (ciphertext IS NULL) = (key_id IS NULL) AND (key_ref IS NULL) = (key_store IS NULL)),
    ADD CONSTRAINT oauth_key_rotation CHECK ((rotation_state = 'rotating') = (next_public_jwk IS NOT NULL)
        AND (rotation_state = 'rotating') = (rotation_started_at IS NOT NULL)
        AND (next_ciphertext IS NULL) = (next_key_id IS NULL) AND (next_key_ref IS NULL) = (next_key_store IS NULL)
        AND num_nonnulls(next_ciphertext, next_key_ref) <= 1
        AND (next_public_jwk IS NULL) = (num_nonnulls(next_ciphertext, next_key_ref) = 0)),
    ADD CONSTRAINT oauth_key_org CHECK (org_id IS NOT NULL OR (key_ref IS NULL AND next_key_ref IS NULL)),
    ADD CONSTRAINT oauth_key_crypto CHECK ((crypto_ciphertext IS NULL) = (crypto_key_id IS NULL));

-- +goose Down
-- The phase 2 table holds one built-in key: down needs it built in and no
-- rotation in progress (the next key signs once the rotation settles).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM oauth_signing_key WHERE key_ref IS NOT NULL OR next_key_ref IS NOT NULL) THEN
        RAISE EXCEPTION 'oauth_signing_key: keys are in a key store; rotate them back to built-in keys before downgrade';
    END IF;
    IF EXISTS (SELECT 1 FROM oauth_signing_key WHERE rotation_state = 'rotating') THEN
        RAISE EXCEPTION 'oauth_signing_key: finish the OAuth key rotation before downgrade';
    END IF;
END;
$$;
-- +goose StatementEnd
ALTER TABLE oauth_signing_key
    DROP CONSTRAINT oauth_key_crypto,
    DROP CONSTRAINT oauth_key_org,
    DROP CONSTRAINT oauth_key_rotation,
    DROP CONSTRAINT oauth_key_material,
    DROP COLUMN crypto_key_id,
    DROP COLUMN crypto_ciphertext,
    DROP COLUMN rotation_started_at,
    DROP COLUMN rotation_state,
    DROP COLUMN next_key_ref,
    DROP COLUMN next_key_store,
    DROP COLUMN next_public_jwk,
    DROP COLUMN next_key_id,
    DROP COLUMN next_ciphertext,
    DROP COLUMN org_id,
    DROP COLUMN key_ref,
    DROP COLUMN key_store,
    DROP COLUMN generation,
    ALTER COLUMN key_id SET NOT NULL,
    ALTER COLUMN ciphertext SET NOT NULL;
