-- Secret store kinds and auth methods come from the kind registry (stage 34):
-- any kind or method name, refs of any scheme. The material rule of 00420
-- (approle and token carry a secret) moves to code; CHECK
-- (auth_secret_ciphertext IS NULL) = (key_id IS NULL) stays.

-- +goose Up
ALTER TABLE secret_store
    DROP CONSTRAINT secret_store_kind_check,
    DROP CONSTRAINT secret_store_auth_method_check,
    DROP CONSTRAINT secret_store_check1,
    ADD CONSTRAINT secret_store_kind_check CHECK (kind ~ '^[a-z][a-z0-9_]{0,31}$'),
    ADD CONSTRAINT secret_store_auth_method_check CHECK (auth_method ~ '^[a-z][a-z0-9_]{0,31}$');
ALTER TABLE credential
    DROP CONSTRAINT credential_ref_check,
    ADD CONSTRAINT credential_ref_check CHECK (ref IS NULL OR (ref ~ '^[a-z][a-z0-9]{0,15}://' AND length(ref) <= 1024));

-- +goose Down
-- The phase 3 checks come back only while every store is vault and every
-- ref is vault://.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM secret_store WHERE kind <> 'vault')
        OR EXISTS (SELECT 1 FROM credential WHERE ref NOT LIKE 'vault://%') THEN
        RAISE EXCEPTION 'non-vault secret stores exist';
    END IF;
END;
$$;
-- +goose StatementEnd
ALTER TABLE credential
    DROP CONSTRAINT credential_ref_check,
    ADD CONSTRAINT credential_ref_check CHECK (ref IS NULL OR (ref LIKE 'vault://%' AND length(ref) <= 1024));
ALTER TABLE secret_store
    DROP CONSTRAINT secret_store_kind_check,
    DROP CONSTRAINT secret_store_auth_method_check,
    ADD CONSTRAINT secret_store_kind_check CHECK (kind IN ('vault')),
    ADD CONSTRAINT secret_store_auth_method_check CHECK (auth_method IN ('jwt', 'kubernetes', 'approle', 'token')),
    ADD CONSTRAINT secret_store_check1 CHECK ((auth_method IN ('approle', 'token')) = (auth_secret_ciphertext IS NOT NULL));
