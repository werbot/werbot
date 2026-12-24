-- name: LockUser :exec
-- The user's row before any row that refers to it (lock order: ensureDeletable).
-- NO KEY: rows that refer to the user are still inserted meanwhile.
-- As werbot_app it locks only the user of the scope (dbx.InOrg); anybody else is no row,
-- and nothing says so.
SELECT id FROM users WHERE id = @id FOR NO KEY UPDATE;

-- name: LockUserByEmail :one
-- LockUser of the user with email; one whose email changed meanwhile is no row.
SELECT id FROM users WHERE lower(email) = @email FOR NO KEY UPDATE;

-- name: LockUserForDeletion :one
-- FOR UPDATE waits for every transaction that inserted a row referring to the
-- user, a new membership too, and makes later ones wait: their foreign keys
-- take KEY SHARE, which FOR NO KEY UPDATE lets pass.
SELECT id FROM users WHERE id = @id FOR UPDATE;

-- name: LockLoginMember :one
-- The user, then the membership, both FOR SHARE (lock order: ensureDeletable):
-- a change of the account (a new password) or of the role, the removal and the
-- deletion of the account wait for the session, parallel logins of the user do
-- not. A transaction that changes the user later takes LockUser first: of two
-- that upgrade this lock one deadlocks. An expired membership is no row; support:
-- a temporary one.
WITH u AS MATERIALIZED (SELECT id FROM users WHERE id = @user_id FOR SHARE)
SELECT m.role, (m.disabled_at IS NOT NULL)::bool AS disabled, (m.support_request_id IS NOT NULL)::bool AS support
FROM u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND (m.expires_at IS NULL OR m.expires_at > now()) FOR SHARE OF m;

-- name: IsInstanceAdmin :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = @id AND instance_admin);
