-- +goose Up
-- Whether people may decide requests under the policy from a chat (Slack,
-- Teams, Telegram); off for every existing policy.
ALTER TABLE approval_policy ADD COLUMN chat_approve bool NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE approval_policy DROP COLUMN chat_approve;
