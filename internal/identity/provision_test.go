package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// provision runs Provision of in for orgID in its own werbot_system
// transaction: Provision finds and creates users outside the organization.
func provision(t *testing.T, svc *Service, pool *pgxpool.Pool, orgID uuid.UUID, in ProvisionInput) (id uuid.UUID, created bool, err error) {
	t.Helper()
	err = dbx.System(context.Background(), pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		id, created, err = svc.Provision(context.Background(), tx, orgID, in)
		return err
	})
	return id, created, err
}

// userRow is the email, login, name and password hash of id.
func userRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) []string {
	t.Helper()
	var email, login, name, hash string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT email, login, name, password_hash FROM users WHERE id = $1", id).Scan(&email, &login, &name, &hash))
	return []string{email, login, name, hash}
}

func TestProvisionNewUser(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")

	id, created, err := provision(t, svc, pool, org, ProvisionInput{Email: " Alice@Example.com "})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, []string{"alice@example.com", "alice", "alice@example.com", ""}, userRow(t, pool, id), "name defaults to the email")
	assert.Equal(t, principal.RoleMember, roleOf(t, pool, org, id))

	id, created, err = provision(t, svc, pool, org, ProvisionInput{Email: "alice@other.io", Name: "Alice Other"})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, []string{"alice@other.io", "alice-2", "Alice Other", ""}, userRow(t, pool, id))

	id, _, err = provision(t, svc, pool, org, ProvisionInput{Email: "c@x.io", LoginHint: "Carol.Smith@corp.example"})
	require.NoError(t, err)
	assert.Equal(t, "carol-smith", userRow(t, pool, id)[1], "the login comes from the hint")

	for _, email := range []string{"", "  ", "nobody", "a@"} {
		_, _, err = provision(t, svc, pool, org, ProvisionInput{Email: email})
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, email)
	}
	assert.Equal(t, 3, countRows(t, pool, "SELECT count(*) FROM users"))
}

func TestProvisionExistingUser(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "acme"), seedOrg(t, pool, "other")
	bob := seedUser(t, pool, other, "bob", principal.RoleAdmin)
	setEmailVerified(t, pool, bob)
	verifyDomain(t, pool, org, "example.com")
	dave := seedUser(t, pool, org, "dave", principal.RoleAdmin)

	id, created, err := provision(t, svc, pool, org, ProvisionInput{Email: "BOB@example.com", Name: "ignored"})
	require.NoError(t, err)
	assert.Equal(t, []any{bob, false}, []any{id, created}, "the user of another organization joins by the verified domain")
	assert.Equal(t, principal.RoleMember, roleOf(t, pool, org, bob))
	assert.Equal(t, principal.RoleAdmin, roleOf(t, pool, other, bob), "the other membership stays")
	assert.Equal(t, "bob", userRow(t, pool, bob)[2], "the user is not changed")

	id, created, err = provision(t, svc, pool, org, ProvisionInput{Email: "dave@example.com"})
	require.NoError(t, err)
	assert.Equal(t, []any{dave, false}, []any{id, created})
	assert.Equal(t, principal.RoleAdmin, roleOf(t, pool, org, dave), "a member keeps the role")
}

// TestProvisionPasswordUnusable: a provisioned user never signs in with a password.
func TestProvisionPasswordUnusable(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	seedUser(t, pool, org, "olga", principal.RoleOwner)
	_, err := svc.Login(context.Background(), "olga@example.com", testPassword, "test")
	require.NoError(t, err, "positive control: a password user signs in")

	_, _, err = provision(t, svc, pool, org, ProvisionInput{Email: "eve@example.com"})
	require.NoError(t, err)
	for _, password := range []string{"", testPassword, "anything"} {
		_, err = svc.Login(context.Background(), "eve@example.com", password, "test")
		require.ErrorIs(t, err, errInvalidCredentials, password)
	}
}

// TestProvisionLeavesAccount: while others hold the membership, an organization that creates a
// member again has the account, for which sign-ins to other organizations wait, for half a
// second and not for as long as another change of a member waits (changeLockWait).
func TestProvisionLeavesAccount(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	again := func() error {
		return s.svc.ChangingMembers(t.Context(), s.org, func(ctx context.Context) error {
			return dbx.System(ctx, s.svc.pool, "test", func(tx pgx.Tx) error {
				id, _, err := s.svc.Provision(ctx, tx, s.org, ProvisionInput{Email: "bob@example.com"})
				if err != nil {
					return err
				}
				return s.svc.Reactivate(ctx, tx, s.org, id, "scim:x")
			})
		})
	}
	require.NoError(t, again(), "control: nobody holds it")
	held(t, s.pool, memberRow+" FOR UPDATE", s.org, s.bob)
	begin := time.Now()
	require.True(t, apperr.IsBusy(again()))
	assert.Less(t, time.Since(begin), 2*time.Second)
}
