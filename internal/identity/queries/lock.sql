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
