-- +goose Up
-- org_export: an encrypted copy of the data of an organization that its owner
-- asked for. store and enc_key are as in recording: the storage of the object
-- and the id of the data key that it is sealed with. They and object_key are
-- set before the first byte is stored, so a failed export that has them can
-- have left an object there. skipped_recordings > 0: the export is not complete.
-- failure_code: why it failed, an S3 code or a word of the server. replaced_by:
-- the export that expired this one before its time, by becoming ready.
CREATE TABLE org_export (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    requested_by uuid NULL REFERENCES users (id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'running', 'ready', 'failed', 'expired')),
    store text NULL CHECK (store IN ('fs', 's3') OR store ~ '^org:[0-9a-f]{32}$'),
    enc_key text NULL,
    object_key text NULL,
    bytes bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    skipped_recordings int NOT NULL DEFAULT 0 CHECK (skipped_recordings >= 0),
    failure_code text NULL CHECK (failure_code ~ '^[A-Za-z0-9 ._-]{1,64}$'),
    expires_at timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    replaced_by uuid NULL,
    UNIQUE (id, org_id),
    FOREIGN KEY (replaced_by, org_id) REFERENCES org_export (id, org_id) ON DELETE SET NULL (replaced_by),
    CHECK (replaced_by IS NULL OR (status = 'expired' AND replaced_by <> id)),
    CHECK (status <> 'ready' OR (store IS NOT NULL AND enc_key IS NOT NULL AND object_key IS NOT NULL AND expires_at IS NOT NULL)),
    CHECK ((status = 'failed') = (failure_code IS NOT NULL))
);
CREATE INDEX org_export_org ON org_export (org_id, created_at DESC);
SELECT werbot_org_rls('org_export');

-- +goose Down
DROP TABLE org_export;
