-- +goose Up
-- Queries, commands and tool calls of a session's querylog, one row per line,
-- written by querylog.ingest. created_at is the ingest time (partition key);
-- t is when the operation ran. session_id has no FK: the event outlives its
-- session. Partitions are created only by werbot_month_partitions (00400).
CREATE TABLE query_event (
    id uuid NOT NULL DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    session_id uuid NOT NULL,
    t timestamptz NOT NULL,
    kind text NOT NULL CHECK (kind <> ''),
    text text NOT NULL DEFAULT '' CHECK (octet_length(text) <= 4096),
    db text NOT NULL DEFAULT '',
    classes text[] NOT NULL DEFAULT '{}',
    tables text[] NOT NULL DEFAULT '{}',
    decision text NOT NULL DEFAULT '',
    rows bigint NOT NULL DEFAULT 0,
    duration_us bigint NOT NULL DEFAULT 0,
    error text NOT NULL DEFAULT '',
    xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX query_event_org_xid_idx ON query_event (org_id, xid, id);
SELECT werbot_month_partitions('query_event', now(), now() + interval '3 months');

-- +goose Down
DROP TABLE query_event;
