package supportaccess

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// meeting is an operation of the service on a stand that is ready for it, as a
// function of the transaction.
type meeting func(s *stand, tx pgx.Tx) error

func meetings(t *testing.T) map[string]func(*stand) meeting {
	t.Helper()
	create := func(change ...func(*NewRequest)) func(*stand) meeting {
		return func(*stand) meeting {
			return func(s *stand, tx pgx.Tx) error {
				_, err := s.svc.Create(context.Background(), tx, s.ask(change...))
				return err
			}
		}
	}
	return map[string]func(*stand) meeting{
		"request": create(), "emergency": create(emergency),
		"grant": func(s *stand) meeting {
			r, err := s.create(s.ask())
			require.NoError(t, err)
			return func(s *stand, tx pgx.Tx) error {
				_, err := s.svc.Grant(context.Background(), tx, r.OrgID, s.staff, r.Role, r.Duration, r.Reason, r.ID)
				return err
			}
		},
	}
}

// TestMeetsAccountDeletion: a request, an emergency access and a start meet the
// deletion of the account of the requester. Whichever comes second waits; there is no
// deadlock, and no access is left.
func TestMeetsAccountDeletion(t *testing.T) {
	for name, prepare := range meetings(t) {
		remove := func(s *stand) error {
			return s.system(func(tx pgx.Tx) error {
				_, err := s.ids.DeleteUser(context.Background(), tx, one[string](t, s, "SELECT email FROM users WHERE id = $1", s.staff))
				return err
			})
		}
		check := func(t *testing.T, s *stand) {
			t.Helper()
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM users WHERE id = $1", s.staff))
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL"))
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM support_access_request WHERE status IN ('pending', 'active')"))
		}
		t.Run(name+" first", func(t *testing.T) {
			s := newStand(t)
			s.newStaff(t, "Olaf") // another instance admin remains
			op := prepare(s)
			var done <-chan error
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				err := op(s, tx)
				done = s.started(t, func() error { return remove(s) })
				assert.Empty(t, done, "the deletion waits")
				return err
			}))
			require.NoError(t, <-done)
			check(t, s)
		})
		t.Run("deletion before "+name, func(t *testing.T) {
			s := newStand(t)
			s.newStaff(t, "Olaf")
			op := prepare(s)
			var done <-chan error
			s.endAccounts(func(ctx context.Context, tx pgx.Tx, user uuid.UUID) error {
				done = s.started(t, func() error { return s.system(func(tx pgx.Tx) error { return op(s, tx) }) })
				assert.Empty(t, done, name+" waits")
				return s.svc.AccountDeleted(ctx, tx, user)
			})
			require.NoError(t, remove(s))
			require.ErrorIs(t, <-done, apperr.ErrNotFound)
			check(t, s)
		})
	}
}

// TestMeetsOrgDeletion is TestMeetsAccountDeletion for the deletion of the
// organization by the real orglife.Lifecycle: after it nothing starts.
func TestMeetsOrgDeletion(t *testing.T) {
	for name, prepare := range meetings(t) {
		remove := func(s *stand, signOut func(context.Context, pgx.Tx, uuid.UUID) error) error {
			stores := orglife.NewStores(nil, nil, "disk", http.DefaultClient, nil)
			life := orglife.NewLifecycle(s.pool, stores, func(context.Context) ([]recordings.Window, error) { return nil, nil },
				signOut, slog.New(slog.DiscardHandler))
			admin := one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'")
			_, err := life.DeleteByAdmin(context.Background(), principal.Principal{UserID: admin, OrgID: s.home, InstanceAdmin: true}, s.a.ID)
			return err
		}
		t.Run(name+" first", func(t *testing.T) {
			s := newStand(t)
			s.newStaff(t, "Olaf")
			op := prepare(s)
			var done <-chan error
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				err := op(s, tx)
				done = s.started(t, func() error { return remove(s, s.ids.RevokeOrgSessions) })
				assert.Empty(t, done, "the deletion waits")
				return err
			}))
			require.NoError(t, <-done)
			assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM support_access_request WHERE org_id = $1", s.a.ID))
		})
		t.Run("deletion before "+name, func(t *testing.T) {
			s := newStand(t)
			s.newStaff(t, "Olaf")
			op := prepare(s)
			before := s.all(t).rows["support_access_request"]
			var done <-chan error
			require.NoError(t, remove(s, func(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
				done = s.started(t, func() error { return s.system(func(tx pgx.Tx) error { return op(s, tx) }) })
				assert.Empty(t, done, name+" waits")
				return s.ids.RevokeOrgSessions(ctx, tx, org)
			}))
			require.ErrorIs(t, <-done, orgstate.ErrPendingDeletion)
			assert.Equal(t, before, s.all(t).rows["support_access_request"])
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL"))
		})
	}
}

// TestLockOrder: whoever holds one of the rows gets the later ones of the order
// account, organization, membership, request while the service waits.
func TestLockOrder(t *testing.T) {
	const (
		account      = "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE"
		organization = "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE NOWAIT"
		member       = "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')"
		request      = "SELECT FROM support_access_request WHERE org_id = $1 FOR UPDATE NOWAIT"
	)
	for name, prepare := range meetings(t) {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			op := prepare(s)
			during := func(held string, args []any, then string) {
				t.Helper()
				stop := errors.New("stop")
				tx, err := s.sys.Begin(t.Context())
				require.NoError(t, err)
				defer tx.Rollback(context.Background()) //nolint:errcheck // lets the service go on after a failure
				_, err = tx.Exec(t.Context(), held, args...)
				require.NoError(t, err)
				done := s.started(t, func() error {
					return s.system(func(tx pgx.Tx) error { return errors.Join(op(s, tx), stop) })
				})
				assert.Empty(t, done, "waits for %s", held)
				_, err = tx.Exec(t.Context(), then, s.a.ID)
				require.NoError(t, err, "%s, then %s", held, then)
				require.NoError(t, tx.Rollback(t.Context()))
				require.EqualError(t, <-done, stop.Error(), "it goes on")
			}
			during(account, []any{s.staff}, organization)
			during(organization, []any{s.a.ID}, request)
			if name != "request" {
				during(member, []any{s.a.ID, s.staff}, request)
			}
		})
	}
}

// TestDecisionLockOrder: while a decision waits for the account, the organization or
// a membership, the rows that come later in the order are free.
func TestDecisionLockOrder(t *testing.T) {
	const (
		account      = "SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR NO KEY UPDATE"
		organization = "SELECT FROM organization WHERE id = $1 AND $2::uuid IS NOT NULL FOR NO KEY UPDATE"
		owners       = "SELECT FROM membership WHERE org_id = $1 AND role = 'owner' AND $2::uuid IS NOT NULL FOR NO KEY UPDATE"
		own          = "SELECT FROM membership WHERE user_id = $2 AND org_id <> $1 FOR NO KEY UPDATE"
		request      = "SELECT FROM support_access_request WHERE org_id = $1 AND $2::uuid IS NOT NULL FOR UPDATE"
	)
	s := newStand(t)
	waits := func(name string, d verdict, id uuid.UUID, first string, later ...string) {
		t.Helper()
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck // lets the service go on after a failure
		_, err = tx.Exec(t.Context(), first, s.a.ID, s.staff)
		require.NoError(t, err)
		done := s.started(t, func() error { _, err := d(context.Background(), owner(s.a.ID, s.a.Owner), id); return err })
		require.Empty(t, done, "%s waits for %s", name, first)
		for _, then := range later {
			_, err = tx.Exec(t.Context(), then+" NOWAIT", s.a.ID, s.staff)
			require.NoError(t, err, "%s: %s, then %s", name, first, then)
		}
		require.NoError(t, tx.Rollback(t.Context()))
		require.NoError(t, <-done, name)
	}
	for name, d := range s.decisions() {
		order := map[string][]string{"approve": {account, organization, own, request}, "deny": {account, organization, owners, request},
			"revoke": {account, owners, request}}[name]
		for i, first := range order[:len(order)-1] {
			r := d.ready(t)
			waits(name, d.do, r.ID, first, order[i+1:]...)
			if s.now(t, r.ID).Status == statusActive {
				_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), r.ID)
				require.NoError(t, err)
			}
		}
	}
	waits("approve", s.svc.Approve, s.waiting(t).ID, owners, request)
	const decider = "SELECT FROM users WHERE id IN (SELECT user_id FROM membership WHERE org_id = $1 AND role = 'owner') AND $2::uuid IS NOT NULL FOR NO KEY UPDATE"
	waits("revoke", s.svc.Revoke, one[uuid.UUID](t, s, "SELECT id FROM support_access_request WHERE status = 'active'"), decider, owners, request)
}
