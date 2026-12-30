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

-- name: LockOrgsDeletedBy :exec
-- The organizations whose deletion the user asked for: the end of the account clears
-- deleted_by there. After the account and before the queues and memberships (queue.go).
SELECT id FROM organization WHERE deleted_by = @user_id::uuid ORDER BY id FOR NO KEY UPDATE;

-- name: LockLoginMember :one
-- The user, then the membership, both FOR SHARE (lock order: ensureDeletable):
-- a change of the account (a new password) or of the role, the removal and the
-- deletion of the account wait for the session, parallel logins of the user do
-- not. A transaction that changes the user later takes LockUser first: of two
-- that upgrade this lock one deadlocks. An expired membership is no row. A temporary one
-- (support) is a row only with support, after QueueForSwitch, and then no other is.
WITH u AS MATERIALIZED (SELECT id FROM users WHERE id = @user_id FOR SHARE)
SELECT m.role, (m.disabled_at IS NOT NULL)::bool AS disabled, (m.support_request_id IS NOT NULL)::bool AS support
FROM u JOIN membership m ON m.user_id = u.id
WHERE m.org_id = @org_id AND (m.support_request_id IS NOT NULL) = @support::bool AND (m.expires_at IS NULL OR m.expires_at > now()) FOR SHARE OF m;

-- name: ShareUser :exec
-- The user as in LockLoginMember.
SELECT id FROM users WHERE id = @id FOR SHARE;

-- name: LockReplacedSession :exec
-- After ShareUser and before QueueForSwitch, whose lock must not wait for whoever ends or
-- shares the sign-in that ReplaceSession deletes.
SELECT id FROM user_session WHERE id = @id FOR UPDATE;

-- name: QueueForSwitch :exec
-- The queue before the temporary membership of the user, in a statement of its own: who
-- waits there to end the access goes first (support_end_queue).
SELECT pg_advisory_xact_lock_shared(support_end_queue(@org_id::uuid, @user_id::uuid));

-- name: IsInstanceAdmin :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = @id AND instance_admin);

-- name: RemoveInstanceAdmin :one
-- No row: the user is no instance admin. At the commit support_access_over ends the
-- support access of the user.
UPDATE users SET instance_admin = false WHERE id = @id AND instance_admin RETURNING email;
