-- +goose Up
-- When a disabled member was last enabled again: from then it takes a place in
-- the plan as a new member does. NULL: never.
ALTER TABLE membership ADD COLUMN enabled_at timestamptz NULL;

-- +goose Down
ALTER TABLE membership DROP COLUMN enabled_at;
