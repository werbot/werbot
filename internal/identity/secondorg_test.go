package identity

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSecondOrganizationKeepsAdmin: the second organization of an installation is refused
// when nobody could manage the installation after it, and only then: every way to create
// one comes here.
func TestSecondOrganizationKeepsAdmin(t *testing.T) {
	const provider = "UPDATE users SET password_hash = ''"
	for name, c := range map[string]struct {
		before  []string
		refused bool // with an owner who is invited later
		own     bool // the same when the instance admin becomes the owner
	}{
		"only through a provider":        {before: []string{provider}, refused: true, own: true},
		"with a password":                {},
		"through a verified domain":      {before: []string{provider, "INSERT INTO org_domain (org_id, domain, token, verified_at) SELECT id, 'example.com', repeat('x', 43), now() FROM organization"}},
		"nobody managed it before":       {before: []string{provider, "UPDATE users SET instance_admin = false"}},
		"the third organization":         {before: []string{provider, "INSERT INTO organization (name) VALUES ('Second')"}},
		"an admin where SSO is enforced": {before: []string{"UPDATE org_setting SET sso_enforced = true"}, refused: true},
	} {
		for who, refused := range map[string]bool{"invited": c.refused, "own": c.own} {
			t.Run(name+"/"+who, func(t *testing.T) {
				svc, pool, _ := newTestService(t)
				carl := seedUser(t, pool, seedOrg(t, pool, "Acme"), "carl", principal.RoleAdmin)
				setInstanceAdmin(t, pool, carl, true)
				for _, q := range c.before {
					_, err := pool.Exec(t.Context(), q)
					require.NoError(t, err)
				}
				organizations := count(t, pool, "SELECT count(*) FROM organization")
				err := createSecond(t.Context(), svc, map[string]uuid.UUID{"own": carl}[who])
				if !refused {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
				assert.ErrorContains(t, err, "with a second organization no instance admin could manage the installation: verify the email domain")
				assert.Equal(t, organizations, count(t, pool, "SELECT count(*) FROM organization"))
			})
		}
	}
}

// TestSecondOrganizationDoesNotWait: who creates it has locks that come after the one of the
// installation, so it is busy while somebody else has that one. The third one takes no lock.
func TestSecondOrganizationDoesNotWait(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedOrg(t, pool, "Acme")
	held, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = held.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = held.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
	require.NoError(t, err)

	err = createSecond(t.Context(), svc, uuid.Nil)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "%v", err)
	seedOrg(t, pool, "Second")
	require.NoError(t, createSecond(t.Context(), svc, uuid.Nil))
}

func createSecond(ctx context.Context, svc *Service, owner uuid.UUID) error {
	return dbx.System(ctx, svc.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		_, err := svc.CreateOrganization(ctx, tx, "New", owner)
		return err
	})
}
