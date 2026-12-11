-- +goose Up
-- The module names a gateway instance initialized (InitGateway), sorted and
-- without repeats, as its last heartbeat reported them.
ALTER TABLE gateway_instance ADD modules text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE gateway_instance DROP COLUMN modules;
