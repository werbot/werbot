-- +goose Up
-- An organization's audit export destination. The secret is sealed by
-- secretbox. A new row's cursors start at the current snapshot, never at all
-- history, whatever path inserts it; Reset moves them back explicitly.
CREATE TABLE audit_sink (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    kind text NOT NULL CHECK (kind IN ('webhook', 'syslog', 'otlp')),
    format text NOT NULL CHECK (format IN ('ocsf', 'native', 'cef')),
    categories text[] NOT NULL
        CHECK (cardinality(categories) > 0 AND categories <@ ARRAY['audit', 'sessions', 'queries', 'tool_calls']),
    config jsonb NOT NULL DEFAULT '{}',
    secret_ciphertext bytea,
    key_id text,
    enabled bool NOT NULL DEFAULT true,
    cursor_xid xid8 NOT NULL DEFAULT pg_snapshot_xmin(pg_current_snapshot()),
    cursor_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    query_cursor_xid xid8 NOT NULL DEFAULT pg_snapshot_xmin(pg_current_snapshot()),
    query_cursor_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    last_success_at timestamptz,
    last_error text,
    failing_since timestamptz,
    alerted_at timestamptz,
    chain_hash bytea CHECK (chain_hash IS NULL OR length(chain_hash) = 32),
    chain_event_id uuid,
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, name),
    UNIQUE (id, org_id),
    CHECK (format <> 'cef' OR kind = 'syslog'),
    CHECK ((secret_ciphertext IS NULL) = (key_id IS NULL))
);

-- Recordings of ended sessions older than this are deleted; NULL keeps them.
ALTER TABLE org_setting ADD COLUMN recording_retention interval
    CHECK (recording_retention IS NULL OR recording_retention >= interval '1 day');

-- +goose Down
ALTER TABLE org_setting DROP COLUMN recording_retention;
DROP TABLE audit_sink;
