-- name: UserIDByEmail :one
SELECT id FROM users WHERE lower(email) = @email;

-- name: JoinOrg :exec
-- A new membership is a member; an existing one keeps its role and state.
INSERT INTO membership (org_id, user_id, role) VALUES (@org_id, @user_id, 'member')
ON CONFLICT (org_id, user_id) DO NOTHING;

-- name: TeamAndMemberExist :one
SELECT (EXISTS (SELECT 1 FROM team t WHERE t.id = @team_id AND t.org_id = @org_id::uuid)
    AND EXISTS (SELECT 1 FROM membership m WHERE m.org_id = @org_id::uuid AND m.user_id = @user_id))::bool AS ok;

-- name: JoinTeam :execrows
INSERT INTO team_member (team_id, org_id, user_id) VALUES (@team_id, @org_id, @user_id)
ON CONFLICT (team_id, user_id) DO NOTHING;
