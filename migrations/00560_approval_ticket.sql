-- +goose Up
-- The key of the ITSM ticket an access request refers to (a Jira issue key
-- or a ServiceNow number); NULL: none. The composite foreign key target of
-- ee_policy_ticket is approval_policy_id_org_key of 00520, not created here.
ALTER TABLE approval ADD COLUMN ticket text NULL
  CHECK (ticket ~ '^[A-Za-z][A-Za-z0-9_]{0,31}-?[0-9]{1,12}$');

-- +goose Down
ALTER TABLE approval DROP COLUMN ticket;
