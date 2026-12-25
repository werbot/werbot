-- name: UserClaims :one
-- The user's profile, whether they have proven the email, and the names of
-- their teams in the organization, by name; no row unless the user is a member
-- of the organization, or an expired one.
SELECT u.email, u.login, u.name, (u.email_verified_at IS NOT NULL)::bool AS email_verified,
       coalesce(array(SELECT t.name FROM team_member tm JOIN team t ON t.id = tm.team_id AND t.org_id = tm.org_id
                      WHERE tm.user_id = u.id AND tm.org_id = @org_id ORDER BY t.name), '{}')::text[] AS groups
FROM users u JOIN membership m ON m.user_id = u.id AND m.org_id = @org_id
WHERE u.id = @user_id AND (m.expires_at IS NULL OR m.expires_at > now());
