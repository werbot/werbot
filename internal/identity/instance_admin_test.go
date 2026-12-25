package identity

import (
	"context"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// setInstanceAdmin sets the flag of user, as the operator does by SQL.
func setInstanceAdmin(t *testing.T, pool *pgxpool.Pool, user uuid.UUID, on bool) {
	t.Helper()
	tag, err := pool.Exec(context.Background(), "UPDATE users SET instance_admin = $2 WHERE id = $1", user, on)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// TestSetupGrantsInstanceAdmin: Setup makes the first user an instance
// admin; a user who accepts an invitation, as an owner too, is none.
func TestSetupGrantsInstanceAdmin(t *testing.T) {
	svc, pool, q := newTestService(t)
	token, err := svc.Setup(t.Context(), setupInput("owner@example.com", "owner"), "test")
	require.NoError(t, err)
	owner, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	assert.True(t, owner.InstanceAdmin)

	raw := invite(principal.With(t.Context(), owner), t, svc, q, "bob@example.com", principal.RoleOwner)
	token, err = svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Login: "bob", Name: "Bob", Password: testPassword}, "test")
	require.NoError(t, err)
	bob, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	assert.False(t, bob.InstanceAdmin)
	var admins []uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT array_agg(id) FROM users WHERE instance_admin").Scan(&admins))
	assert.Equal(t, []uuid.UUID{owner.UserID}, admins)
}

// TestSessionCarriesInstanceAdmin: a session cookie and a CLI token carry the
// flag of the user as the database has it at each request, whatever the role;
// an agent run token of the same user never does.
func TestSessionCarriesInstanceAdmin(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	for login, role := range map[string]string{"alice": principal.RoleMember, "bob": principal.RoleOwner} {
		user := seedUser(t, s.pool, org, login, role)
		token := s.cliLogin(t, org, user).AccessToken
		_, cookie := loginCtx(t, s.svc, login)
		carries := func(token string) (session, bearer bool) {
			t.Helper()
			p, err := s.svc.AuthenticateSession(t.Context(), cookie)
			require.NoError(t, err)
			b, ok := whoami(t, s.srv, bearerHeader(token))
			require.True(t, ok)
			require.Equal(t, [2]string{role, role}, [2]string{p.Role, b.Role})
			return p.InstanceAdmin, b.InstanceAdmin
		}

		for _, want := range []bool{false, true, false} {
			setInstanceAdmin(t, s.pool, user, want)
			session, cli := carries(token)
			assert.Equal(t, want, session, "%s: cookie, at the next request", role)
			assert.Equal(t, want, cli, "%s: CLI token, at the next request", role)
		}

		setInstanceAdmin(t, s.pool, user, true)
		session, agent := carries(agentToken(t, s, s.asBearer(t, token, role), uuid.New(), uuid.New()))
		assert.True(t, session, "%s: control: the sponsor is an instance admin", role)
		assert.False(t, agent, "%s: an agent run token", role)
	}
}

// TestGetSessionInstanceAdmin: GetSession answers the caller's flag, whatever
// the role.
func TestGetSessionInstanceAdmin(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	setInstanceAdmin(t, pool, seedUser(t, pool, org, "alice", principal.RoleOwner), true)
	seedUser(t, pool, org, "bob", principal.RoleOwner)
	setInstanceAdmin(t, pool, seedUser(t, pool, org, "carol", principal.RoleMember), true)
	client := newAuthClient(t, svc)
	for login, want := range map[string]bool{"alice": true, "bob": false, "carol": true} {
		_, token := loginCtx(t, svc, login)
		res, err := client.GetSession(t.Context(), withCookie(&werbotv1.GetSessionRequest{}, sessionCookieName(true), token))
		require.NoError(t, err)
		assert.Equal(t, want, res.Msg.GetInstanceAdmin(), login)
	}
}

var (
	sqlComment = regexp.MustCompile(`--.*`)
	sqlChange  = regexp.MustCompile(`(?i)\b(insert\s+into|update\s[^;]*?\sset|merge\s+into)\b`)
)

// instanceAdminWriters are the names of the sqlc queries in src that change
// rows and name users.instance_admin.
func instanceAdminWriters(src string) []string {
	var out []string
	for _, q := range strings.Split(src, "-- name: ")[1:] {
		name, body, _ := strings.Cut(q, " ")
		body = sqlComment.ReplaceAllString(body, "")
		if strings.Contains(strings.ToLower(body), "instance_admin") && sqlChange.MatchString(body) {
			out = append(out, name)
		}
	}
	return out
}

// TestInstanceAdminWriters: among the sqlc queries of the server only the insert of
// Setup gives users.instance_admin, and only Setup runs it. One more query writes the
// column, to take the right away.
func TestInstanceAdminWriters(t *testing.T) {
	assert.Equal(t, []string{"A", "B", "As", "Only", "Upsert"}, instanceAdminWriters(`
-- name: A :exec
INSERT INTO users (email, instance_admin) VALUES (@email, true);
-- name: B :exec
UPDATE users u
SET name = @name, INSTANCE_ADMIN = @on WHERE id = @id;
-- name: C :one
-- Reads instance_admin.
SELECT instance_admin FROM users WHERE id = @id FOR UPDATE;
-- name: D :exec
-- Keeps instance_admin.
UPDATE users SET name = @name WHERE id = @id;
-- name: As :exec
UPDATE users AS u SET instance_admin = @on WHERE u.id = @id;
-- name: Only :exec
WITH x AS (SELECT 1) UPDATE ONLY users u
SET instance_admin = @on WHERE u.id = @id;
-- name: Upsert :exec
MERGE INTO users u USING x ON u.id = x.id WHEN MATCHED THEN UPDATE SET instance_admin = true;`), "control: the scan finds every form of a write")

	var writers, callers, bodies []string
	files := 0
	internal := os.DirFS("..")
	require.NoError(t, fs.WalkDir(internal, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(path, "/dbq/") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := fs.ReadFile(internal, path)
		if err != nil {
			return err
		}
		switch {
		case strings.HasSuffix(path, ".sql"):
			files++
			writers = append(writers, instanceAdminWriters(string(src))...)
			if _, body, ok := strings.Cut(string(src), "-- name: RemoveInstanceAdmin :one"); ok {
				body, _, _ = strings.Cut(body, "-- name: ")
				bodies = append(bodies, strings.TrimSpace(sqlComment.ReplaceAllString(body, "")))
			}
		case strings.HasSuffix(path, ".go") && strings.Contains(string(src), ".CreateInstanceAdmin("):
			callers = append(callers, path)
		}
		return nil
	}))
	assert.Greater(t, files, 10, "control: the query files of the domains")
	assert.Equal(t, []string{"CreateInstanceAdmin", "RemoveInstanceAdmin"}, writers)
	assert.Equal(t, []string{"UPDATE users SET instance_admin = false WHERE id = @id AND instance_admin RETURNING email;"}, bodies)
	assert.Equal(t, []string{"identity/service.go"}, callers)
}
