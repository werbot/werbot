-- name: LockUser :exec
-- The user's row before any row that refers to it (lock order: ensureDeletable).
-- NO KEY: rows that refer to the user are still inserted meanwhile.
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
-- that upgrade this lock one deadlocks.
WITH u AS MATERIALIZED (SELECT id FROM users WHERE id = @user_id FOR SHARE)
SELECT m.role, (m.disabled_at IS NOT NULL)::bool AS disabled
FROM u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id FOR SHARE OF m;

-- name: LockInstanceAdmins :many
-- Every instance admin when user_id is one, else no row and no lock. One who
-- cannot sign in (no enabled membership) does not count as the remaining one.
-- NO KEY: rows that refer to the other admins are still inserted meanwhile.
SELECT u.id, EXISTS (SELECT 1 FROM membership m WHERE m.user_id = u.id AND m.disabled_at IS NULL)::bool AS can_sign_in
FROM users u
WHERE u.instance_admin AND EXISTS (SELECT 1 FROM users c WHERE c.id = @user_id AND c.instance_admin)
ORDER BY u.id FOR NO KEY UPDATE OF u;
