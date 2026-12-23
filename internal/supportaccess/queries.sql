-- Every query runs as werbot_system: an instance admin is no member of the
-- organization, and werbot_app only reads the requests. The transaction locks the
-- account of the requester, then the organization, the memberships, the request.

-- name: LockInstanceAdmin :one
SELECT id FROM users WHERE id = @id AND instance_admin FOR NO KEY UPDATE;

-- name: LockRequester :one
-- The account before the organization, as its deletion locks them. The name is as the
-- person wrote it: the organization gets that of shownName.
SELECT login, name, email FROM users WHERE id = @id FOR NO KEY UPDATE;

-- name: ExpiredRequest :one
-- The open request of the person whose time is over and which nobody has closed
-- yet; there is at most one (support_access_open).
SELECT id FROM support_access_request
WHERE org_id = @org_id AND requested_by = @requested_by AND status IN ('pending', 'active') AND expires_at <= now();

-- name: CloseExpiredRequest :one
UPDATE support_access_request SET status = CASE status WHEN 'active' THEN 'ended' ELSE 'expired' END
WHERE id = @id AND status IN ('pending', 'active') AND expires_at <= now()
RETURNING *;

-- name: RequestFacts :one
-- What decides about a new request. It is a statement of its own after the lock of
-- the organization: only so it sees what a transaction that had the lock before
-- wrote. Without a row of settings no emergency access is allowed.
SELECT o.name,
       EXISTS (SELECT 1 FROM membership m
               WHERE m.org_id = o.id AND m.user_id = @requested_by AND m.support_request_id IS NULL) AS is_member,
       (EXISTS (SELECT 1 FROM totp_secret t WHERE t.user_id = @requested_by AND t.confirmed_at IS NOT NULL)
           OR EXISTS (SELECT 1 FROM webauthn_credential w WHERE w.user_id = @requested_by))::bool AS has_factor,
       EXISTS (SELECT 1 FROM org_setting s
               WHERE s.org_id = o.id AND s.support_emergency_access = 'allowed') AS emergency_allowed
FROM organization o WHERE o.id = @org_id;

-- name: EmergencyBlock :one
-- What closes the emergency access to the organization the longest: an emergency
-- access, from its start and whatever became of it, or a denial by an owner. A request
-- that is denied without somebody who did it counts as little as one that has expired.
-- As RequestFacts it comes after the lock of the organization.
SELECT (status = 'denied')::bool AS denied,
       ((CASE status WHEN 'denied' THEN decided_at ELSE started_at END) + interval '24 hours')::timestamptz AS until
FROM support_access_request
WHERE org_id = @org_id AND (emergency AND started_at > now() - interval '24 hours'
    OR status = 'denied' AND decided_by IS NOT NULL AND decided_at > now() - interval '24 hours')
ORDER BY until DESC LIMIT 1;

-- name: EnabledOwners :many
-- email_verified_at is not asked for: accounts from before that column have none.
SELECT u.id, u.email FROM membership m JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role = 'owner' AND m.disabled_at IS NULL
ORDER BY u.id;

-- name: InsertRequest :one
-- No row: the person has an open request in the organization.
INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, ticket, role,
    duration, emergency, expires_at)
VALUES (@org_id, @requested_by, @requester_name, @requester_email, @reason, @ticket, @role,
    make_interval(secs => @duration_secs::float8), @emergency, now() + make_interval(secs => @decision_secs::float8))
ON CONFLICT (org_id, requested_by) WHERE status IN ('pending', 'active') DO NOTHING
RETURNING *;

-- name: AccessEnd :one
-- When an access of the length ends that starts now by a request that waits for its
-- decision. It locks nothing: the membership comes before the request.
SELECT (now() + make_interval(secs => @duration_secs::float8))::timestamptz AS expires_at FROM support_access_request
WHERE id = @id AND org_id = @org_id AND requested_by = @requested_by AND status = 'pending' AND expires_at > now();

-- name: StartRequest :one
UPDATE support_access_request SET status = 'active', role = @role, duration = make_interval(secs => @duration_secs::float8),
    started_at = now(), expires_at = @expires_at, decided_at = coalesce(decided_at, now())
WHERE id = @id AND org_id = @org_id AND requested_by = @requested_by AND status = 'pending' AND expires_at > now()
RETURNING *;

-- name: MarkMailFailed :one
-- No row: marked already, or the organization is gone.
UPDATE support_access_request SET mail_failed_at = now() WHERE id = @id AND mail_failed_at IS NULL
RETURNING *;
