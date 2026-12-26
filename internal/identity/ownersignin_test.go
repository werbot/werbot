package identity

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// listerFake is a connector that tells its providers by organization, and with plans only
// those of an organization whose plan has its feature or is not known.
type listerFake struct {
	formConnectorFake
	of    map[uuid.UUID][]sdk.IdPInfo
	err   error
	plans *limits.Plans
}

func (l *listerFake) List(_ context.Context, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	return l.of[orgID], l.err
}

func (l *listerFake) ListProviders(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	if tx == nil {
		return nil, errors.New("no transaction")
	}
	if l.plans != nil {
		if plan, known := l.plans.Get(ctx, orgID); known && !slices.Contains(plan.Features, l.Feature()) {
			return nil, l.err
		}
	}
	return l.of[orgID], l.err
}

// ownerStand is an organization with two owners, alice without a password and bob with
// one, an enabled provider and a member; and organization B with the same rows.
type ownerStand struct {
	svc             *Service
	pool            *pgxpool.Pool
	org, idp        uuid.UUID
	alice, bob, joe uuid.UUID
	b, idpB         uuid.UUID
	conn            *listerFake
}

func newOwnerStand(t *testing.T, connectors ...sdk.AuthConnector) *ownerStand {
	t.Helper()
	svc, pool, _ := newTestService(t)
	s := &ownerStand{svc: svc, pool: pool, conn: &listerFake{formConnectorFake: formConnectorFake{kind: "dir"}, of: map[uuid.UUID][]sdk.IdPInfo{}}}
	for _, c := range append(connectors, s.conn) {
		require.NoError(t, svc.cfg.Connectors.Add(c))
	}
	s.org, s.b = seedOrg(t, pool, "Acme"), seedOrg(t, pool, "B")
	s.alice, s.bob = seedUser(t, pool, s.org, "alice", principal.RoleOwner), seedUser(t, pool, s.org, "bob", principal.RoleOwner)
	s.joe = seedUser(t, pool, s.org, "joe", principal.RoleMember)
	seedUser(t, pool, s.b, "alice-b", principal.RoleOwner)
	s.idp, s.idpB = seedProvider(t, pool, s.org, "corp", true), seedProvider(t, pool, s.b, "corp", true)
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1 OR login = 'alice-b'", s.alice)
	return s
}

func (s *ownerStand) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

// as is the context of an owner of the organization with a session.
func (s *ownerStand) as(user uuid.UUID) context.Context {
	return principal.With(context.Background(), principal.Principal{UserID: user, OrgID: s.org, Role: principal.RoleOwner, AuthMethod: principal.AuthMethodCookie})
}

// off deletes the provider of the organization as alice.
func (s *ownerStand) off() error {
	return s.svc.WithdrawProvider(s.as(s.alice), s.org, s.idp, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), "DELETE FROM idp_oidc WHERE id = $1 AND org_id = $2", s.idp, s.org)
		return err
	})
}

// state is what a refusal leaves as it was, B included.
func (s *ownerStand) state(t *testing.T) string {
	t.Helper()
	var out string
	require.NoError(t, s.pool.QueryRow(context.Background(), `SELECT
		(SELECT string_agg(org_id || ' ' || user_id || ' ' || role, ',' ORDER BY org_id, user_id) FROM membership) || '|' ||
		(SELECT coalesce(string_agg(id || ' ' || enabled, ',' ORDER BY id), '') FROM idp_oidc) || '|' ||
		(SELECT count(*) FROM audit_event) || '|' || (SELECT count(*) FROM users)`).Scan(&out))
	return out
}

// TestWithdrawProvider: the last way in of the owners stays, whatever the organization of
// the way.
func TestWithdrawProvider(t *testing.T) {
	bobOff := func(t *testing.T, s *ownerStand) {
		s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	}
	for name, tc := range map[string]struct {
		set func(t *testing.T, s *ownerStand)
		ok  bool
	}{
		"an owner with a password": {func(*testing.T, *ownerStand) {}, true},
		"no owner with a password": {bobOff, false},
		"the owner with a password is disabled": {func(t *testing.T, s *ownerStand) {
			s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.bob)
		}, false},
		"another provider": {func(t *testing.T, s *ownerStand) { bobOff(t, s); seedProvider(t, s.pool, s.org, "second", true) }, true},
		"another provider, switched off": {func(t *testing.T, s *ownerStand) {
			bobOff(t, s)
			seedProvider(t, s.pool, s.org, "second", false)
		}, false},
		"a provider of a module": {func(t *testing.T, s *ownerStand) {
			bobOff(t, s)
			s.conn.of[s.org] = []sdk.IdPInfo{{ID: uuid.New()}}
		}, true},
		"a provider of a module in B": {func(t *testing.T, s *ownerStand) {
			bobOff(t, s)
			s.conn.of[s.b] = []sdk.IdPInfo{{ID: uuid.New()}}
		}, false},
		"the provider of the verified home": {func(t *testing.T, s *ownerStand) { bobOff(t, s); s.home(t) }, true},
		"the home is being deleted":         {func(t *testing.T, s *ownerStand) { bobOff(t, s); s.home(t); s.purging(t) }, false},
		"the provider was off": {func(t *testing.T, s *ownerStand) {
			bobOff(t, s)
			s.exec(t, "UPDATE idp_oidc SET enabled = false WHERE id = $1", s.idp)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOwnerStand(t)
			tc.set(t, s)
			before := s.state(t)
			err := s.off()
			if !tc.ok {
				require.ErrorIs(t, err, ErrNoOwnerSignIn)
				assert.Equal(t, before, s.state(t), "nothing has changed")
				return
			}
			require.NoError(t, err)
			assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM idp_oidc WHERE id = $1", s.idp))
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM idp_oidc WHERE id = $1 AND enabled", s.idpB), "B keeps its provider")
		})
	}
}

// TestWithdrawProviderUnknown: a connector that does not answer, or cannot, refuses; where
// an owner has a password nobody asks it.
func TestWithdrawProviderUnknown(t *testing.T) {
	down := errors.New("no answer")
	for name, stand := range map[string]func(t *testing.T) (*ownerStand, error){
		"an error": func(t *testing.T) (*ownerStand, error) { s := newOwnerStand(t); s.conn.err = down; return s, down },
		"no lister": func(t *testing.T) (*ownerStand, error) {
			return newOwnerStand(t, &formConnectorFake{kind: "corporate"}), sdk.ErrNotSupported
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, want := stand(t)
			s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
			before := s.state(t)
			require.ErrorIs(t, s.off(), want)
			assert.Equal(t, before, s.state(t))
			s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
			require.NoError(t, s.off(), "control: an owner has a password")
		})
	}
}

// TestWithdrawProviderTransaction: fn runs as werbot_app in the organization, and its error
// undoes what it wrote.
func TestWithdrawProviderTransaction(t *testing.T) {
	s := newOwnerStand(t)
	stop := errors.New("stop")
	before := s.state(t)
	err := s.svc.WithdrawProvider(s.as(s.alice), s.org, s.idp, func(tx pgx.Tx) error {
		var role, org, user string
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT current_user, current_setting('werbot.org_id'), current_setting('werbot.user_id')").Scan(&role, &org, &user))
		assert.Equal(t, [3]string{"werbot_app", s.org.String(), s.alice.String()}, [3]string{role, org, user})
		tag, err := tx.Exec(t.Context(), "DELETE FROM idp_oidc")
		require.NoError(t, err)
		assert.EqualValues(t, 1, tag.RowsAffected(), "the provider of B is not seen")
		return stop
	})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, before, s.state(t))
}

// TestOwnerWhoSignsInStays: with no provider left, the last owner with a password keeps the
// role, the membership and the account; the other owner and members go.
func TestOwnerWhoSignsInStays(t *testing.T) {
	s := newOwnerStand(t)
	ways := map[string]func(id uuid.UUID, login string) error{
		"role": func(id uuid.UUID, _ string) error {
			return s.svc.UpdateMemberRole(s.as(s.bob), id, principal.RoleAdmin)
		},
		"removal": func(id uuid.UUID, _ string) error { return s.svc.RemoveMember(s.as(s.bob), id) },
		"account": func(_ uuid.UUID, login string) error {
			_, err := deleteUser(t.Context(), s.svc, login+"@example.com")
			return err
		},
		"request of the person": func(id uuid.UUID, _ string) error { return s.svc.RequestAccountDeletion(s.as(id)) },
	}
	require.NoError(t, s.off())
	before := s.state(t)
	for name, take := range ways {
		require.ErrorIs(t, take(s.bob, "bob"), ErrNoOwnerSignIn, name)
		assert.Equal(t, before, s.state(t), name)
	}
	require.NoError(t, ways["request of the person"](s.alice, "alice"), "alice could not sign in before either")
	require.NoError(t, ways["role"](s.alice, "alice"))
	s.exec(t, "UPDATE membership SET role = 'owner' WHERE user_id = $1", s.alice)
	require.NoError(t, ways["removal"](s.joe, "joe"))

	s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.alice, testPasswordHash())
	for _, name := range []string{"request of the person", "role"} {
		require.NoError(t, ways[name](s.bob, "bob"), "control: alice has a password now")
	}
	s.exec(t, "UPDATE membership SET role = 'owner' WHERE user_id = $1", s.bob)
	require.NoError(t, ways["account"](s.bob, "bob"))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'owner'", s.b), "B")
}

// TestProviderAndOwnerDoNotBothGo: of the provider and the last owner with a password, taken
// away at the same time, one stays.
func TestProviderAndOwnerDoNotBothGo(t *testing.T) {
	s := newOwnerStand(t)
	for name, take := range map[string]func() error{
		"role":    func() error { return s.svc.UpdateMemberRole(s.as(s.alice), s.bob, principal.RoleAdmin) },
		"removal": func() error { return s.svc.RemoveMember(s.as(s.alice), s.bob) },
	} {
		for range 8 {
			s.exec(t, `INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner') ON CONFLICT (org_id, user_id) DO UPDATE SET role = 'owner'`, s.org, s.bob)
			s.exec(t, "DELETE FROM idp_oidc WHERE org_id = $1", s.org)
			s.idp = seedProvider(t, s.pool, s.org, "corp", true)
			var errs [2]error
			var wg sync.WaitGroup
			wg.Go(func() { errs[0] = s.off() })
			wg.Go(func() { errs[1] = take() })
			wg.Wait()
			require.True(t, (errs[0] == nil) != (errs[1] == nil), "%s: exactly one passes: %v", name, errs)
			require.ErrorIs(t, errors.Join(errs[:]...), ErrNoOwnerSignIn, name)
		}
	}
}

// TestLastTwoProvidersDoNotBothGo: of the last two providers, withdrawn at the same time,
// one stays.
func TestLastTwoProvidersDoNotBothGo(t *testing.T) {
	s := newOwnerStand(t)
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	for range 8 {
		s.exec(t, "DELETE FROM idp_oidc WHERE org_id = $1", s.org)
		one, two := *s, *s
		one.idp, two.idp = seedProvider(t, s.pool, s.org, "one", true), seedProvider(t, s.pool, s.org, "two", true)
		var errs [2]error
		var wg sync.WaitGroup
		wg.Go(func() { errs[0] = one.off() })
		wg.Go(func() { errs[1] = two.off() })
		wg.Wait()
		require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one passes: %v", errs)
		require.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM idp_oidc WHERE org_id = $1", s.org))
	}
}

// TestWithdrawProviderWaitsForOwners: the change waits for one of the owners that has not
// ended, also in another process, and sees it; the provider is locked after the owners.
func TestWithdrawProviderWaitsForOwners(t *testing.T) {
	s := newOwnerStand(t)
	err := lockedDuring(t, s.pool, s.off, "the provider is not locked yet",
		func(tx pgx.Tx) error {
			if _, err := lockOwners(t.Context(), newStore(tx), s.org, s.bob); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", s.org, s.bob)
			return err
		}, lock("SELECT 1 FROM idp_oidc WHERE id = $1 FOR UPDATE NOWAIT", s.idp))
	require.ErrorIs(t, err, ErrNoOwnerSignIn)
}
