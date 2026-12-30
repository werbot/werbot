package modules

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const createdPassword = "correct horse battery"

// TestHostIdentityCreate: a module makes an account and an organization that the person owns
// and signs in to with the password, also where only instance admins create organizations.
func TestHostIdentityCreate(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	b := dbtest.Seed(t, pool)
	_, err := sys.Exec(t.Context(), "UPDATE installation SET org_creation = 'admins'")
	require.NoError(t, err)
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	h := keepHost(t, Config{Pool: pool, Identity: svc}, sdk.Module{Name: "t"})
	id := h.Identity()
	rows := func(query string, args ...any) (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), query, args...).Scan(&n))
		return n
	}
	inB := rows("SELECT count(*) FROM membership WHERE org_id = $1", b.OrgID)
	events := rows("SELECT count(*) FROM audit_event")
	create := func(email, org string) (user, orgID uuid.UUID, err error) {
		err = h.System(t.Context(), "module:t:create", func(tx pgx.Tx) (err error) {
			if user, err = id.CreateUser(t.Context(), tx, email, "Alice", createdPassword); err != nil {
				return err
			}
			orgID, err = id.CreateOrganization(t.Context(), tx, org, user)
			return err
		})
		return user, orgID, err
	}
	user, org, err := create("alice@example.org", "Acme")
	require.NoError(t, err)
	assert.Equal(t, 1, rows("SELECT count(*) FROM membership WHERE org_id = $1", org))
	assert.Equal(t, 1, rows("SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'owner'", org, user))
	assert.Equal(t, 1, rows("SELECT count(*) FROM org_setting WHERE org_id = $1", org))
	assert.Equal(t, events, rows("SELECT count(*) FROM audit_event"), "the module writes the event")

	res, err := svc.Login(t.Context(), "alice@example.org", createdPassword, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), res.Token)
	require.NoError(t, err)
	assert.Equal(t, [2]any{org, principal.RoleOwner}, [2]any{p.OrgID, p.Role})
	assert.False(t, p.InstanceAdmin)

	orgs := rows("SELECT count(*) FROM organization")
	_, _, err = create("Alice@example.org", "Second")
	require.ErrorIs(t, err, sdk.ErrAlreadyExists)
	for name, tc := range map[string]struct {
		org   string
		owner uuid.UUID
		want  error
	}{
		"no owner":                 {"X", uuid.Nil, sdk.ErrInvalidArgument},
		"an unknown owner":         {"X", uuid.New(), sdk.ErrNotFound},
		"no name":                  {"", user, sdk.ErrInvalidArgument},
		"a name of 129 characters": {strings.Repeat("я", 129), user, sdk.ErrInvalidArgument},
	} {
		err := h.System(t.Context(), "module:t:create", func(tx pgx.Tx) error {
			_, err := id.CreateOrganization(t.Context(), tx, tc.org, tc.owner)
			return err
		})
		require.ErrorIs(t, err, tc.want, name)
	}
	assert.Equal(t, orgs, rows("SELECT count(*) FROM organization"))
	assert.Equal(t, inB, rows("SELECT count(*) FROM membership WHERE org_id = $1", b.OrgID), "B")
}

// TestHostKeepsOwnerSignIn: with the connector of a module and the plan of the organization,
// the question answers the error of the sdk.
func TestHostKeepsOwnerSignIn(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a := dbtest.Seed(t, pool)
	_, err := sys.Exec(t.Context(), "UPDATE users SET password_hash = ''")
	require.NoError(t, err)
	plans, _ := planned(t, map[uuid.UUID]sdk.Plan{a.OrgID: planOf(sdk.FeatureSAML)})
	conns := identity.NewConnectors()
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler), Connectors: conns})
	var h sdk.Host
	newTestHost(t, Config{Pool: pool, Identity: svc, Connectors: conns, Plans: plans}, grants{sdk.FeatureSAML: full},
		connectorModule(&listingConnector{stubConnector{kind: "saml", feature: sdk.FeatureSAML}}, &h, sdk.FeatureSAML))
	keeps := func(lost ...sdk.Feature) error {
		require.NoError(t, h.Identity().LearnOwnerPlans(t.Context(), a.OrgID))
		return h.Identity().ChangingMembers(t.Context(), a.OrgID, func(ctx context.Context) error {
			return h.System(ctx, "module:m:plan", func(tx pgx.Tx) error { return h.Identity().KeepsOwnerSignIn(ctx, tx, a.OrgID, lost) })
		})
	}
	require.ErrorIs(t, keeps(sdk.FeatureSAML), sdk.ErrNoOwnerSignIn)
	require.NoError(t, keeps(sdk.FeatureSCIM))
	_, err = sys.Exec(t.Context(), "UPDATE users SET password_hash = 'x' WHERE id = $1", a.OwnerID)
	require.NoError(t, err)
	require.NoError(t, keeps(sdk.FeatureSAML), "control: an owner has a password")
}
