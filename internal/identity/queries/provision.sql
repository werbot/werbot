-- name: UserIDByEmail :one
SELECT id FROM users WHERE lower(email) = @email;

-- name: JoinOrg :exec
-- A new membership is a member; an existing one keeps its role and state.
INSERT INTO membership (org_id, user_id, role) VALUES (@org_id, @user_id, 'member')
ON CONFLICT (org_id, user_id) DO NOTHING;

-- name: TeamAndMemberExist :one
SELECT (EXISTS (SELECT 1 FROM team t WHERE t.id = @team_id AND t.org_id = @org_id::uuid)
    AND EXISTS (SELECT 1 FROM membership m WHERE m.org_id = @org_id::uuid AND m.user_id = @user_id))::bool AS ok;

-- name: TeamExists :one
SELECT EXISTS (SELECT 1 FROM team WHERE id = @team_id AND org_id = @org_id::uuid);

-- name: NotMembers :many
-- Those of users who are no members of the organization.
SELECT u::uuid FROM unnest(@users::uuid[]) u WHERE NOT EXISTS (SELECT 1 FROM membership m WHERE m.org_id = @org_id::uuid AND m.user_id = u);

-- name: JoinTeamAll :execrows
-- JoinTeam for each of users, by user_id.
INSERT INTO team_member (team_id, org_id, user_id) SELECT @team_id::uuid, @org_id::uuid, u FROM unnest(@users::uuid[]) u ORDER BY u
ON CONFLICT (team_id, user_id) DO NOTHING;

-- name: JoinTeam :execrows
INSERT INTO team_member (team_id, org_id, user_id) VALUES (@team_id, @org_id, @user_id)
ON CONFLICT (team_id, user_id) DO NOTHING;
