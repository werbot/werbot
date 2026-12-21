-- +goose Up
-- org_limit: limits set for one organization beside its plan; internal/limits
-- applies the smaller of the two. set_by names who set the row.
CREATE TABLE org_limit (
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    "limit" text NOT NULL CHECK ("limit" ~ '^[a-z][a-z0-9_]{0,63}$'),
    value bigint NOT NULL CHECK (value >= 0),
    set_by text NOT NULL CHECK (length(set_by) BETWEEN 1 AND 128),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, "limit")
);
SELECT werbot_org_rls('org_limit');

-- +goose Down
DROP TABLE org_limit;
