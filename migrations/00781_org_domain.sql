-- +goose Up
-- Email domains of an organization. It proves one with token in a DNS TXT
-- record; verified_at NULL: not proven, checked_at: the last DNS check that
-- found the record.
-- Several organizations may claim a domain, one holds it verified.
CREATE TABLE org_domain (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    domain text NOT NULL CHECK (domain = lower(domain) AND length(domain) BETWEEN 3 AND 253),
    token text NOT NULL CHECK (length(token) = 43),
    verified_at timestamptz NULL,
    checked_at timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, domain)
);
CREATE UNIQUE INDEX org_domain_verified_key ON org_domain (domain) WHERE verified_at IS NOT NULL;
CREATE INDEX org_domain_due_idx ON org_domain (checked_at) WHERE verified_at IS NOT NULL;
SELECT werbot_org_rls('org_domain');

-- +goose Down
DROP TABLE org_domain;
