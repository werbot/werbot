-- +goose Up
-- Session events (sdk Sessions.Events) read the first and the last query
-- events of one session by time and count them. On the partitioned parent,
-- so every monthly partition, also one created later, has it.
CREATE INDEX query_event_org_session_idx ON query_event (org_id, session_id, t);

-- +goose Down
DROP INDEX query_event_org_session_idx;
