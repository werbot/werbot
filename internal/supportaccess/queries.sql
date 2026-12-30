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
-- The open request of the person that is over by its time or its membership (reason, as
-- in DueRequests) and which nobody has closed yet; there is at most one
-- (support_access_open).
SELECT sqlc.embed(r), (CASE WHEN r.expires_at > now() THEN m.disabled_reason ELSE 'expired' END)::text AS reason
FROM support_access_request r LEFT JOIN membership m ON m.support_request_id IS NOT NULL AND m.support_request_id = r.id
WHERE r.org_id = @org_id AND r.requested_by = @requested_by AND r.status IN ('pending', 'active')
  AND (r.expires_at <= now() OR m.disabled_at IS NOT NULL);

-- name: GetRequest :one
SELECT * FROM support_access_request WHERE id = @id;

-- name: OpenRequests :many
-- Of an organization, or of a person: without both there is no row. The accesses end in this
-- order, that of everybody: by person, and those of one person by organization.
SELECT * FROM support_access_request
WHERE (org_id = sqlc.narg(org_id)::uuid OR requested_by = sqlc.narg(requested_by)::uuid) AND status IN ('pending', 'active')
ORDER BY requested_by, org_id, id;

-- name: LockRequestersNow :many
-- LockRequester of everybody with an open request to the organization, without waiting:
-- an account that somebody else has is no row.
SELECT id FROM users WHERE id IN (SELECT requested_by FROM support_access_request
    WHERE org_id = @org_id AND status IN ('pending', 'active'))
ORDER BY id FOR NO KEY UPDATE SKIP LOCKED;

-- name: LockAccounts :exec
-- LockRequester of several people, in the order of their ids, as a purge locks them.
SELECT id FROM users WHERE id = ANY(@ids::uuid[]) ORDER BY id FOR NO KEY UPDATE;

-- name: QueueForEnd :exec
-- Before LockTemporaryMember and EndMember, and a statement of its own: no session
-- start of the person passes it (support_end_queue).
SELECT pg_advisory_xact_lock(support_end_queue(@org_id::uuid, @user_id::uuid));

-- name: EndEverywhere :exec
-- Before the requests of the person are closed one after the other.
SELECT support_end_all(@user_id, @reason);

-- name: LockTemporaryMember :one
-- When the access of a request is over, and why before its time: the person lost the
-- right to support others (support_access_over), or the organization disabled the
-- temporary membership itself ('': neither). No row: the membership is gone.
SELECT least(expires_at, disabled_at)::timestamptz AS over, coalesce(disabled_reason, '')::text AS lost
FROM membership WHERE org_id = @org_id AND user_id = @user_id AND support_request_id IS NOT NULL AND support_request_id = @request_id FOR UPDATE;

-- name: EndMember :one
-- The access of a request is over now, by an owner or the person (reason). No row: it is
-- over already, and keeps its end and why. The time is that of the end, not that of the
-- call, which can have waited. The statement leaves the key alone, so what refers to the
-- membership does not hold it up.
UPDATE membership SET expires_at = least(expires_at, clock_timestamp()), disabled_at = clock_timestamp(), disabled_reason = @reason::text
WHERE org_id = @org_id AND user_id = @user_id AND support_request_id = @request_id AND support_request_id IS NOT NULL AND disabled_at IS NULL
RETURNING least(expires_at, disabled_at)::timestamptz AS over;

-- name: AccessNow :one
-- Whether the access of a request goes on, and lost as in LockTemporaryMember. No row: the
-- membership is gone.
SELECT (disabled_at IS NULL AND expires_at > now())::bool AS lasts, coalesce(disabled_reason, '')::text AS lost
FROM membership WHERE support_request_id IS NOT NULL AND support_request_id = @request_id;

-- name: IsOwner :one
-- Without a lock: one who loses the role at the same time counts as an owner still.
SELECT EXISTS (SELECT 1 FROM membership WHERE org_id = @org_id AND user_id = @user_id AND role = 'owner' AND disabled_at IS NULL);

-- name: CloseRequest :one
-- No row: it does not have the status was any more. over: when the access is over by its
-- membership (NULL: it had none). It is not before the start, as it is when the
-- transaction that took the right away began before the approval. Only an owner denies:
-- the request keeps who did it and when, and no emergency access starts for a day.
UPDATE support_access_request SET status = @status,
    expires_at = greatest(started_at, least(expires_at, now(), sqlc.narg(over)::timestamptz)),
    decided_by = CASE WHEN @status = 'denied' THEN sqlc.narg(closed_by)::uuid ELSE decided_by END,
    decided_at = CASE WHEN @status = 'denied' THEN now() ELSE decided_at END
WHERE id = @id AND status = @was
RETURNING *;

-- name: LockMemberships :many
-- The membership that lets owner decide about the organization, and the own ones of
-- requester (NULL: not asked), which decide whether they may support others: opens, an
-- enabled one in an organization that is neither blocked nor being deleted, and blocks, a disabled one,
-- wherever else it is. A disabled one in the organization itself is not locked: it does
-- not decide, nor block the requester, who is a member then, and whoever changes a member
-- there locks the owners first. Whoever disables or removes a membership has done it
-- before this statement ends, or waits for the transaction and then ends an access that
-- it has started (support_access_over). The order is that of everybody (identity/queue.go):
-- by organization, and in each one the enabled owners before anybody else, as whoever
-- changes a member locks them; so the owners alone are in the order of
-- identity.ensureDeletable.
-- The organizations are not locked: a deletion or a block that comes after this look ends no
-- access of its members but the entries of a parent (readMSP), so it is as one that comes
-- after the start.
SELECT (m.org_id = @org_id AND m.user_id = @owner AND m.role = 'owner')::bool AS decides,
       (m.user_id IS NOT DISTINCT FROM sqlc.narg(requester)::uuid AND m.disabled_at IS NULL
           AND EXISTS (SELECT 1 FROM organization o WHERE o.id = m.org_id AND o.state IN ('active', 'suspended')))::bool AS opens,
       (m.user_id IS NOT DISTINCT FROM sqlc.narg(requester)::uuid AND m.disabled_at IS NOT NULL)::bool AS blocks
FROM membership m
WHERE m.support_request_id IS NULL AND (m.disabled_at IS NULL OR m.org_id <> @org_id)
  AND (m.user_id = sqlc.narg(requester)::uuid OR (m.org_id = @org_id AND m.user_id = @owner))
ORDER BY m.org_id, (m.role = 'owner' AND m.disabled_at IS NULL) DESC, m.user_id FOR SHARE OF m;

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
-- that is denied without somebody who did it counts as little as one that has expired,
-- and one of the parent organization says nothing about support.
-- As RequestFacts it comes after the lock of the organization.
SELECT (status = 'denied')::bool AS denied,
       ((CASE status WHEN 'denied' THEN decided_at ELSE started_at END) + interval '24 hours')::timestamptz AS until
FROM support_access_request
WHERE org_id = @org_id AND (emergency AND started_at > now() - interval '24 hours'
    OR status = 'denied' AND msp_name = '' AND decided_by IS NOT NULL AND decided_at > now() - interval '24 hours')
ORDER BY until DESC LIMIT 1;

-- name: MSPParent :one
-- The parent of the organization, and whether the person is an enabled owner or admin
-- there; support of the parent is neither. After LockMemberships both stay so until the
-- transaction ends: the parent changes only under the lock of the organization. No row:
-- the organization has none, or there is no such organization.
SELECT p.id, p.name, EXISTS (SELECT 1 FROM membership m WHERE m.org_id = p.id AND m.user_id = @user_id
    AND m.role IN ('owner', 'admin') AND m.disabled_at IS NULL AND m.support_request_id IS NULL) AS admin
FROM organization o JOIN organization p ON p.id = o.parent_id WHERE o.id = @org_id;

-- name: ParentOf :one
SELECT parent_id FROM organization WHERE id = @org_id;

-- name: MSPStanding :one
-- Whether the parent enters without an approval. A change of the setting waits, or this
-- waits for it. No row: there are no settings, and the parent asks.
SELECT (msp_access = 'standing')::bool AS standing FROM org_setting WHERE org_id = @org_id FOR SHARE;

-- name: MSPRefused :one
-- Whether an owner has denied a request of the parent or revoked an access of it, whoever
-- had it, within the time. The membership tells a revocation whose request nobody has
-- closed yet (endAccess).
SELECT EXISTS (SELECT 1 FROM support_access_request r
    LEFT JOIN membership m ON m.support_request_id IS NOT NULL AND m.support_request_id = r.id AND m.disabled_reason = 'revoked'
    WHERE r.org_id = @org_id AND r.msp_name <> ''
      AND r.created_at > now() - make_interval(secs => @within_secs::float8) - interval '1 day' -- none is open for a day
      AND CASE WHEN r.status = 'denied' THEN r.decided_at WHEN r.status = 'revoked' THEN r.expires_at ELSE m.disabled_at END
        > now() - make_interval(secs => @within_secs::float8));

-- name: EnabledOwners :many
-- email_verified_at is not asked for: accounts from before that column have none.
SELECT u.id, u.email FROM membership m JOIN users u ON u.id = m.user_id
WHERE m.org_id = @org_id AND m.role = 'owner' AND m.disabled_at IS NULL
ORDER BY u.id;

-- name: InsertRequest :one
-- No row: the person has an open request in the organization.
INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, ticket, role,
    duration, emergency, msp_name, expires_at)
VALUES (@org_id, @requested_by, @requester_name, @requester_email, @reason, @ticket, @role,
    make_interval(secs => @duration_secs::float8), @emergency, @msp_name, now() + make_interval(secs => @decision_secs::float8))
ON CONFLICT (org_id, requested_by) WHERE status IN ('pending', 'active') DO NOTHING
RETURNING *;

-- name: AccessEnd :one
-- When an access of the length ends that starts now by a request that waits for its
-- decision. It locks nothing: the membership comes before the request.
SELECT (now() + make_interval(secs => @duration_secs::float8))::timestamptz AS expires_at FROM support_access_request
WHERE id = @id AND org_id = @org_id AND requested_by = @requested_by AND status = 'pending' AND expires_at > now();

-- name: StartRequest :one
-- After the membership, which comes before the request. decided_by: the owner who approves
-- it (NULL: it starts without one).
UPDATE support_access_request SET status = 'active', role = @role, duration = make_interval(secs => @duration_secs::float8),
    started_at = now(), expires_at = @expires_at, decided_at = coalesce(decided_at, now()), decided_by = @decided_by
WHERE id = @id AND org_id = @org_id AND requested_by = @requested_by AND status = 'pending' AND expires_at > now()
RETURNING *;

-- name: MarkMailFailed :one
-- No row: marked already, or the organization is gone.
UPDATE support_access_request SET mail_failed_at = now() WHERE id = @id AND mail_failed_at IS NULL
RETURNING *;

-- name: ListRequests :many
-- Of an organization, or of a person: without both there is no row. The open ones come
-- first. shown, ends: the status and the end as CloseRequest leaves them, although nobody
-- may have closed the request yet that is over (DueRequests): an owner or the person has
-- ended the access (endAccess), it is disabled for another reason, or the time is over.
SELECT sqlc.embed(r), o.name AS org_name, effective.status::text AS shown,
    greatest(r.started_at, least(r.expires_at, m.expires_at, m.disabled_at))::timestamptz AS ends
FROM support_access_request r JOIN organization o ON o.id = r.org_id
    LEFT JOIN membership m ON m.org_id = r.org_id AND m.user_id = r.granted_to AND m.support_request_id = r.id AND m.support_request_id IS NOT NULL
    CROSS JOIN LATERAL (SELECT CASE
        WHEN m.disabled_reason IN ('revoked', 'ended') THEN m.disabled_reason
        WHEN m.disabled_at IS NOT NULL OR r.status = 'active' AND r.expires_at <= now() THEN 'ended'
        WHEN r.status = 'pending' AND r.expires_at <= now() THEN 'expired'
        ELSE r.status END AS status) effective
WHERE (r.org_id = sqlc.narg(org_id)::uuid OR r.requested_by = sqlc.narg(requested_by)::uuid)
  AND (sqlc.narg(id)::uuid IS NULL OR r.id = sqlc.narg(id))
  AND (@status::text = '' OR effective.status = @status)
ORDER BY effective.status IN ('pending', 'active') DESC, r.created_at DESC, r.id DESC LIMIT 200;

-- name: ActiveAccesses :many
-- status and granted_to are for the indexes: the banner asks at every page of every
-- member. An access has both.
SELECT r.id, m.expires_at::timestamptz AS expires_at, r.requester_name, r.emergency, r.msp_name
FROM support_access_request r JOIN membership m ON m.org_id = r.org_id AND m.user_id = r.granted_to AND m.support_request_id = r.id
WHERE r.org_id = @org_id AND r.status = 'active' AND m.support_request_id IS NOT NULL AND m.disabled_at IS NULL AND m.expires_at > now()
ORDER BY m.expires_at, r.id;

-- name: DueRequests :many
-- The open requests whose time is over, and the accesses whose membership is disabled:
-- the person has lost the right to support others (support_access_over), or the
-- organization has done it itself (SCIM). reason: expired, or why it is disabled. With
-- id only that one.
SELECT r.id, r.org_id, (CASE WHEN r.expires_at > now() THEN m.disabled_reason ELSE 'expired' END)::text AS reason
FROM support_access_request r LEFT JOIN membership m ON m.support_request_id IS NOT NULL AND m.support_request_id = r.id
WHERE r.status IN ('pending', 'active') AND (sqlc.narg(id)::uuid IS NULL OR r.id = sqlc.narg(id))
  AND (r.expires_at <= now() OR m.disabled_at IS NOT NULL);

-- name: LockRequesterOf :one
-- LockRequester of a request, but without waiting. No row: somebody has the account,
-- as another server that closes the request, or it is gone.
SELECT id FROM users WHERE id = (SELECT requested_by FROM support_access_request r WHERE r.id = @id)
FOR NO KEY UPDATE SKIP LOCKED;

-- name: SessionsLeft :many
-- The requests that give no access any more and have a live session that nobody has
-- asked to end: its start crossed the end of the access, or nobody has closed the request
-- yet whose membership is disabled.
SELECT r.id, r.org_id FROM session s JOIN support_access_request r ON r.id = s.support_request_id AND r.org_id = s.org_id
WHERE (s.ended_at IS NULL OR s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL)
  AND s.terminate_requested_at IS NULL AND (r.status <> 'active'
    OR EXISTS (SELECT 1 FROM membership m WHERE m.support_request_id IS NOT NULL AND m.support_request_id = r.id AND m.disabled_at IS NOT NULL))
GROUP BY r.id;

-- name: OpenEntries :many
-- The open requests of a parent organization for its children, in the order of OpenRequests.
SELECT * FROM support_access_request
WHERE org_id IN (SELECT id FROM organization WHERE parent_id = @parent_id) AND msp_name <> '' AND status IN ('pending', 'active')
ORDER BY requested_by, org_id, id;

-- name: LockEntrantsNow :many
-- LockRequestersNow for OpenEntries.
SELECT id FROM users WHERE id IN (SELECT requested_by FROM support_access_request
    WHERE org_id IN (SELECT id FROM organization WHERE parent_id = @parent_id) AND msp_name <> '' AND status IN ('pending', 'active'))
ORDER BY id FOR NO KEY UPDATE SKIP LOCKED;
