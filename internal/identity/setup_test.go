package identity

import (
	"fmt"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// setupState is what GetSetupState answers: needs_setup and no_accounts.
func setupState(t *testing.T, svc *Service) [2]bool {
	t.Helper()
	res, err := NewHandler(svc).GetSetupState(t.Context(), connect.NewRequest(&werbotv1.GetSetupStateRequest{}))
	require.NoError(t, err)
	return [2]bool{res.Msg.GetNeedsSetup(), res.Msg.GetNoAccounts()}
}

var (
	neverSetUp = [2]bool{true, false}
	withPeople = [2]bool{false, false}
	noAccounts = [2]bool{false, true}
)

// TestSetupStateCloud: the login page learns whether to look for the sign-up. A source of
// plans alone makes no cloud.
func TestSetupStateCloud(t *testing.T) {
	cloud := func(svc *Service) bool {
		t.Helper()
		res, err := NewHandler(svc).GetSetupState(t.Context(), connect.NewRequest(&werbotv1.GetSetupStateRequest{}))
		require.NoError(t, err)
		return res.Msg.GetCloud()
	}
	s := newPlannedService(t)
	assert.True(t, cloud(s.svc))
	s.svc.cfg.PlanLimits.SetCloud(nil)
	assert.False(t, cloud(s.svc), "a source without the license")
	own, _, _ := newTestService(t)
	assert.False(t, cloud(own), "no source")
}

func withoutAccounts(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), "DELETE FROM users")
	require.NoError(t, err)
}

// TestSetupStaysClosed: the setup of the web UI works once. It stays closed without
// any account too, before and after an operator set the installation up again.
func TestSetupStaysClosed(t *testing.T) {
	svc, pool, _ := newTestService(t)
	closed := func() {
		t.Helper()
		before := count(t, pool, "SELECT count(*) FROM users")
		_, err := svc.Setup(t.Context(), setupInput("eve@example.com", "eve"), "test")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		assert.Equal(t, before, count(t, pool, "SELECT count(*) FROM users"))
	}
	require.Equal(t, neverSetUp, setupState(t, svc))
	_, err := svc.Setup(t.Context(), setupInput("owner@example.com", "owner"), "test")
	require.NoError(t, err, "control")
	require.Equal(t, withPeople, setupState(t, svc))
	closed()

	withoutAccounts(t, pool)
	require.Equal(t, noAccounts, setupState(t, svc))
	closed()
	require.NoError(t, svc.SetupByOperator(t.Context(), setupInput("owner@example.com", "owner")))
	require.Equal(t, withPeople, setupState(t, svc))
	closed()
	withoutAccounts(t, pool)
	closed()
}

// TestSetupByOperator: it makes what Setup makes, but no session, leaves the
// organizations that exist alone and has an event of its own in the journal of the
// installation. With an account it is refused.
func TestSetupByOperator(t *testing.T) {
	for name, again := range map[string]bool{"first setup": false, "without accounts": true} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			var rest uuid.UUID
			if again {
				rest = seedOrg(t, pool, "Rest")
				_, err := pool.Exec(t.Context(), "UPDATE installation SET setup_at = now()")
				require.NoError(t, err)
			}
			require.NoError(t, svc.SetupByOperator(t.Context(), setupInput(" Owner@Example.com", "owner")))
			assert.Zero(t, count(t, pool, "SELECT count(*) FROM user_session"))
			assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", rest))
			assert.Equal(t, 1, count(t, pool, `SELECT count(*) FROM audit_event e JOIN users u ON u.id::text = e.target_id JOIN organization o ON o.id::text = e.data->>'org_id'
				WHERE e.org_id IS NULL AND e.actor_kind = 'system' AND e.actor_user_id IS NULL AND e.action = 'instance.setup'
					AND e.data->>'email' = 'owner@example.com' AND e.data->>'name' = o.name`))
			assert.Zero(t, count(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'auth.setup' OR data::text LIKE '%' || $1 || '%'", testPassword))

			ctx, _ := loginCtx(t, svc, "owner")
			p, _ := principal.From(ctx)
			assert.True(t, p.InstanceAdmin)
			assert.Equal(t, principal.RoleOwner, p.Role)

			err := svc.SetupByOperator(t.Context(), setupInput("eve@example.com", "eve"))
			require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			assert.ErrorContains(t, err, "the installation has an account")
			assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users"))

			withoutAccounts(t, pool)
			assert.Equal(t, noAccounts, setupState(t, svc), "the page is closed")
		})
	}
}

// TestRefusedSetupLeavesInstallationOpen: a first setup that fails half-way leaves nothing.
func TestRefusedSetupLeavesInstallationOpen(t *testing.T) {
	svc, pool, _ := newTestService(t)
	in := setupInput("owner@example.com", "owner")
	in.OrganizationName = ""
	_, err := svc.Setup(t.Context(), in, "test")
	require.Error(t, err)
	require.Error(t, svc.SetupByOperator(t.Context(), in))
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM users"))
	require.Equal(t, neverSetUp, setupState(t, svc))
	in.OrganizationName = "Acme"
	_, err = svc.Setup(t.Context(), in, "test")
	require.NoError(t, err, "control")
}

// TestSetupClosedByAnyAccount: an account that no setup made closes it too.
func TestSetupClosedByAnyAccount(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "owner", principal.RoleOwner)
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM installation WHERE setup_at IS NULL"), "control")
	require.Equal(t, withPeople, setupState(t, svc))
	_, err := svc.Setup(t.Context(), setupInput("eve@example.com", "eve"), "test")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
}

// TestSetupsAtOnce: of several setups by the page and by operators at the same time
// one passes; on an installation that was set up only one of an operator can.
func TestSetupsAtOnce(t *testing.T) {
	for name, again := range map[string]bool{"first setup": false, "without accounts": true} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			if again {
				_, err := pool.Exec(t.Context(), "UPDATE installation SET setup_at = now()")
				require.NoError(t, err)
			}
			errs := make([]error, 6)
			var wg sync.WaitGroup
			for i := range errs {
				wg.Go(func() {
					in := setupInput(fmt.Sprintf("owner%d@example.com", i), fmt.Sprintf("owner%d", i))
					if i%2 == 0 {
						_, errs[i] = svc.Setup(t.Context(), in, "test")
					} else {
						errs[i] = svc.SetupByOperator(t.Context(), in)
					}
				})
			}
			wg.Wait()
			var passed []int
			for i, err := range errs {
				if err == nil {
					passed = append(passed, i)
					continue
				}
				assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
			}
			require.Len(t, passed, 1)
			if again {
				assert.Equal(t, 1, passed[0]%2, "the page stays closed")
			}
			assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users"))
			assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM organization"))
		})
	}
}
