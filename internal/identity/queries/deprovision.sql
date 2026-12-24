-- name: DisableMembership :exec
-- Its sessions end with it, in this one update, because a second update of the row in one
-- transaction locks the user, who comes before the membership (ensureDeletable).
UPDATE membership SET disabled_at = now(), disabled_reason = @reason::text, sessions_revoked_at = clock_timestamp()
WHERE org_id = @org_id AND user_id = @user_id;

-- name: RecordSignOut :exec
-- Records when the sessions of the member were revoked, by the database clock (the clock
-- of session.Service.Now, which stamps authentications), before the sign-ins end: a
-- session start refuses a user who was authenticated at or before it. Once in a
-- transaction, also with DisableMembership: see there. It ends the support access of the
-- member to other organizations (support_access_over), whose rows this organization does
-- not see. A switch to one of them locks that row before the sign-in that it replaces, so
-- this comes first, as DisableMembership does. The account is not locked: row-level
-- security hides it from a transaction that runs for nobody.
UPDATE membership SET sessions_revoked_at = clock_timestamp()
WHERE org_id = @org_id AND user_id = @user_id AND disabled_at IS NULL;

-- name: EnableMembership :execrows
UPDATE membership SET disabled_at = NULL, disabled_reason = NULL
WHERE org_id = @org_id AND user_id = @user_id AND disabled_at IS NOT NULL;
