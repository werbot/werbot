-- +goose Up
-- Email domains of an organization. It proves one with token in a DNS TXT
-- record; verified_at NULL: not proven. checked_at is the last DNS check (the
-- check of Verify that found the record, or any lookup of the org_domain.check
-- job, which looks a domain up once a day);
-- missing_since is the first check of a row of checks that found no record or
-- got no answer, NULL while the record is found. The job ends the
-- verification 7 days after missing_since.
-- Several organizations may claim a domain, one holds it verified.
CREATE TABLE org_domain (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    domain text NOT NULL CHECK (domain = lower(domain) AND length(domain) BETWEEN 3 AND 253),
    token text NOT NULL CHECK (length(token) = 43),
    verified_at timestamptz NULL,
    checked_at timestamptz NULL,
    missing_since timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, domain)
);
CREATE UNIQUE INDEX org_domain_verified_key ON org_domain (domain) WHERE verified_at IS NOT NULL;
CREATE INDEX org_domain_due_idx ON org_domain (checked_at NULLS FIRST, id) WHERE verified_at IS NOT NULL;
SELECT werbot_org_rls('org_domain');

-- +goose Down
DROP TABLE org_domain;
