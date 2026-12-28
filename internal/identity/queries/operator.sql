-- name: ListOwners :many
-- Every owner, the disabled ones too.
SELECT u.email, (m.disabled_at IS NOT NULL)::bool AS disabled
FROM membership m JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role = 'owner' AND m.support_request_id IS NULL
ORDER BY m.user_id;

-- name: OwnerHasSession :one
-- Whether an enabled owner has an open browser session in the organization, or one that can
-- switch to it, or an open CLI session there.
SELECT EXISTS (
    SELECT 1 FROM membership m
    WHERE m.org_id = @org_id AND m.role = 'owner' AND m.disabled_at IS NULL AND m.support_request_id IS NULL AND (
        EXISTS (SELECT 1 FROM user_session s WHERE s.user_id = m.user_id AND s.expires_at > now() AND (s.org_id = m.org_id OR NOT s.idp_bound))
        OR EXISTS (SELECT 1 FROM cli_session c WHERE c.org_id = m.org_id AND c.user_id = m.user_id AND c.revoked_at IS NULL AND c.expires_at > now())));

-- name: ListOwnersToMail :many
-- The active owners, or the one user_id if it is one, by id: the order of their locks.
SELECT u.id, u.email, (u.email_verified_at IS NOT NULL)::bool AS confirmed
FROM membership m JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role = 'owner' AND m.disabled_at IS NULL AND m.support_request_id IS NULL
  AND (sqlc.narg('user_id')::uuid IS NULL OR m.user_id = sqlc.narg('user_id'))
ORDER BY u.id;

-- name: GetOrgName :one
SELECT name FROM organization WHERE id = @id;

-- name: ListSignInOrgs :many
-- The organizations whose providers may let an owner of some organization sign in to it: that
-- one, and those where an owner of it is a member and that verified a domain. It is org_id
-- when user_id owns it; the nil UUID stands for every organization, or for every owner.
SELECT DISTINCT h.org_id
FROM membership a
JOIN membership m ON m.org_id = a.org_id AND m.role = 'owner' AND m.disabled_at IS NULL
JOIN membership h ON h.user_id = m.user_id AND h.support_request_id IS NULL
WHERE a.role = 'owner' AND a.support_request_id IS NULL
  AND (a.org_id = @org_id OR @org_id = '00000000-0000-0000-0000-000000000000'::uuid)
  AND (a.user_id = @user_id OR @user_id = '00000000-0000-0000-0000-000000000000'::uuid)
  AND (h.org_id = a.org_id OR EXISTS (SELECT 1 FROM org_domain d WHERE d.org_id = h.org_id AND d.verified_at IS NOT NULL));
