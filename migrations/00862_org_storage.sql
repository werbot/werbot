-- +goose Up
-- org_storage: the own bucket an organization keeps its new recordings in.
-- secret_ciphertext is sealed with the key of the organization
-- (internal/orglife/orgkey), never with the one of the installation.
CREATE TABLE org_storage (
    org_id uuid PRIMARY KEY REFERENCES organization (id) ON DELETE CASCADE,
    endpoint text NOT NULL CHECK (endpoint ~ '^https://[^/?#]+$'),
    bucket text NOT NULL CHECK (bucket ~ '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$'),
    prefix text NOT NULL DEFAULT '' CHECK (length(prefix) <= 256
        AND (prefix = '' OR prefix ~ '^[A-Za-z0-9!_.*''()/-]+/$')
        AND strpos(prefix, '..') = 0 AND left(prefix, 1) <> '/'),
    region text NOT NULL DEFAULT 'us-east-1' CHECK (length(region) BETWEEN 1 AND 64),
    access_key text NOT NULL CHECK (length(access_key) BETWEEN 1 AND 128),
    secret_ciphertext bytea NOT NULL,
    secret_key_id text NOT NULL CHECK (secret_key_id LIKE 'org:%'),
    verified_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);
SELECT werbot_org_rls('org_storage');

-- enc_version 0: plain chunks, as every version before wrote them. 1: chunks
-- sealed with the key of the organization; only code that seals them writes it.
-- enc_key: the id of that key, the same for every chunk of the recording.
-- store 'org:<hash>': an own bucket of the organization; the hash names its
-- endpoint, bucket and prefix, so a recording never moves to another one.
ALTER TABLE recording
    ADD COLUMN enc_version smallint NOT NULL DEFAULT 0 CHECK (enc_version IN (0, 1)),
    ADD COLUMN enc_key text,
    ADD CONSTRAINT recording_enc_key_check CHECK ((enc_version = 1) = (enc_key IS NOT NULL)),
    DROP CONSTRAINT recording_store_check,
    ADD CONSTRAINT recording_store_check CHECK (store IN ('fs', 's3') OR store ~ '^org:[0-9a-f]{32}$');

-- +goose Down
-- The lock waits for a server that is storing a chunk and stops the next one.
LOCK TABLE recording IN ACCESS EXCLUSIVE MODE;
-- Row-level security hides the rows from the owner, so werbot_system looks.
SET LOCAL ROLE werbot_system;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM recording WHERE enc_version = 1 OR store LIKE 'org:%') THEN
        RAISE EXCEPTION 'recording: encrypted recordings exist; downgrade is not supported';
    END IF;
END $$;
-- +goose StatementEnd
SET LOCAL ROLE werbot_owner;
ALTER TABLE recording
    DROP COLUMN enc_key, -- its CHECK goes with it
    DROP COLUMN enc_version,
    DROP CONSTRAINT recording_store_check,
    ADD CONSTRAINT recording_store_check CHECK (store IN ('fs', 's3'));
DROP TABLE org_storage;
