-- +goose Up
-- The subdomain of an app is its slug (or name): unique in the pool for every resource type.
CREATE UNIQUE INDEX resource_subdomain ON resource (gateway_id, (coalesce(nullif(config->>'slug', ''), name)));

-- +goose Down
DROP INDEX resource_subdomain;
