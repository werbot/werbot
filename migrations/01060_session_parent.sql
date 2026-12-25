-- +goose Up
-- Connectors track (К4): the parent of a child session (an exec or a terminal
-- inside another session). A later track migration may add the same column.
ALTER TABLE session ADD COLUMN IF NOT EXISTS parent_id uuid NULL REFERENCES session(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS session_parent_id_idx ON session (parent_id) WHERE parent_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS session_parent_id_idx;
ALTER TABLE session DROP COLUMN IF EXISTS parent_id;
