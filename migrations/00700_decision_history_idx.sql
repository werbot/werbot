-- +goose Up
-- Decision history (policy simulation) reads an organization's session.deny
-- audit rows and query events of a time window, newest first. On the
-- partitioned parents, so every monthly partition, also one created later,
-- has them.
CREATE INDEX audit_event_session_deny_idx ON audit_event (org_id, created_at DESC) WHERE action = 'session.deny';
CREATE INDEX query_event_org_created_idx ON query_event (org_id, created_at DESC);

-- +goose Down
DROP INDEX query_event_org_created_idx;
DROP INDEX audit_event_session_deny_idx;
