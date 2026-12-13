-- +goose Up
-- An approval keeps the risk score (0–100) modules computed at creation;
-- NULL: not computed. A manual approval policy may carry an auto-approval
-- condition, one Cedar expression over the request context; a module
-- approval rule and a condition never share a policy.
ALTER TABLE approval ADD COLUMN risk int NULL CHECK (risk BETWEEN 0 AND 100);
ALTER TABLE approval_policy ADD COLUMN auto_condition text NULL CHECK (octet_length(auto_condition) BETWEEN 1 AND 1024),
    ADD CONSTRAINT approval_policy_auto_condition_manual CHECK (auto_condition IS NULL OR mode = 'manual'),
    ADD CONSTRAINT approval_policy_auto_condition_rule CHECK (auto_condition IS NULL OR rule IS NULL);

-- +goose Down
ALTER TABLE approval_policy DROP CONSTRAINT approval_policy_auto_condition_rule,
    DROP CONSTRAINT approval_policy_auto_condition_manual,
    DROP COLUMN auto_condition;
ALTER TABLE approval DROP COLUMN risk;
