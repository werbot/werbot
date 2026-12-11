-- +goose Up
-- Multi-step approvals. A policy may name a module rule (manual policies
-- only); (id, org_id) lets module tables reference a policy of their own
-- organization. An approval keeps its current step, the rule and its
-- snapshot taken at creation (set together or not at all) and the deadline
-- of the current step.
ALTER TABLE approval_policy ADD COLUMN rule text NULL CHECK (rule ~ '^[a-z][a-z0-9_]{0,31}$'),
    ADD CONSTRAINT approval_policy_id_org_key UNIQUE (id, org_id),
    ADD CONSTRAINT approval_policy_rule_manual CHECK (rule IS NULL OR mode = 'manual');
ALTER TABLE approval ADD COLUMN step int NOT NULL DEFAULT 0 CHECK (step >= 0),
    ADD COLUMN rule text NULL CHECK (rule ~ '^[a-z][a-z0-9_]{0,31}$'),
    ADD COLUMN rule_snapshot jsonb NULL,
    ADD COLUMN step_deadline timestamptz NULL,
    ADD CONSTRAINT approval_rule_snapshot_check CHECK ((rule IS NULL) = (rule_snapshot IS NULL));
CREATE INDEX approval_step_deadline_idx ON approval (step_deadline) WHERE status = 'pending' AND step_deadline IS NOT NULL;

-- One vote per person and approval. user_id has no FK: a vote outlives its
-- user, like audit_event. Past decisions get no rows (history is in audit).
CREATE TABLE approval_vote (
    approval_id uuid NOT NULL,
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    step int NOT NULL DEFAULT 0 CHECK (step >= 0),
    user_id uuid NOT NULL,
    decision text NOT NULL CHECK (decision IN ('approve', 'deny')),
    comment text NOT NULL DEFAULT '',
    via text NOT NULL DEFAULT 'ui' CHECK (via ~ '^[a-z]{1,16}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (approval_id, user_id),
    FOREIGN KEY (approval_id, org_id) REFERENCES approval(id, org_id) ON DELETE CASCADE
);

-- Approvers a module adds to one step of an approval (e.g. on-call); they
-- count only while their membership exists and is enabled.
CREATE TABLE approval_approver (
    approval_id uuid NOT NULL,
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    step int NOT NULL CHECK (step >= 0),
    user_id uuid NOT NULL,
    source text NOT NULL CHECK (source ~ '^[a-z]{1,16}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (approval_id, step, user_id),
    FOREIGN KEY (approval_id, org_id) REFERENCES approval(id, org_id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, user_id) REFERENCES membership(org_id, user_id) ON DELETE CASCADE
);
-- The cascade from a membership or organization delete finds rows by index.
CREATE INDEX approval_approver_member_idx ON approval_approver (org_id, user_id);

-- +goose Down
DROP INDEX approval_approver_member_idx;
DROP TABLE approval_approver;
DROP TABLE approval_vote;
DROP INDEX approval_step_deadline_idx;
ALTER TABLE approval DROP CONSTRAINT approval_rule_snapshot_check, DROP COLUMN step_deadline,
    DROP COLUMN rule_snapshot, DROP COLUMN rule, DROP COLUMN step;
ALTER TABLE approval_policy DROP CONSTRAINT approval_policy_rule_manual, DROP CONSTRAINT approval_policy_id_org_key,
    DROP COLUMN rule;
