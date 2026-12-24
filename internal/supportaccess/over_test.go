package supportaccess

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// atHome lets the rest of tx run as the modules do: as werbot_app in the organization of
// staff, for nobody, so that row-level security hides the accounts from its locks.
func (s *stand) atHome(tx pgx.Tx) error {
	_, err := tx.Exec(context.Background(), "SELECT set_config('role', 'werbot_app', true), set_config('werbot.org_id', $1, true), set_config('werbot.user_id', '', true)", s.home.String())
	return err
}

// losses are the ways in which staff loses the right to support others, by the
// services that do it, up to the commit of tx.
var losses = map[string]func(s *stand, tx pgx.Tx) error{
	"disabled": func(s *stand, tx pgx.Tx) error {
		if err := s.atHome(tx); err != nil {
			return err
		}
		return s.ids.Deprovision(context.Background(), tx, s.home, s.staff, identity.ReasonSCIM, "scim:1")
	},
	"signed out": func(s *stand, tx pgx.Tx) error {
		if err := s.atHome(tx); err != nil {
			return err
		}
		return s.ids.RevokeSessions(context.Background(), tx, s.home, s.staff, identity.ReasonIdP)
	},
	"no admin": func(s *stand, tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), "UPDATE users SET instance_admin = false WHERE id = $1", s.staff)
		return err
	},
}

// between runs hook once, after the membership of an access has come or gone and
// before the commit.
type between struct {
	Identity
	hook func()
}

func (b between) AddSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, expiresAt time.Time, requestID uuid.UUID) error {
	defer b.hook()
	return b.Identity.AddSupportMember(ctx, tx, orgID, userID, role, expiresAt, requestID)
}

func (b between) RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error {
	defer b.hook()
	return b.Identity.RemoveSupportMember(ctx, tx, orgID, userID, requestID)
}

// newLossStand has a home with two more owners, so that staff can be disabled, and
// another instance admin.
func newLossStand(t *testing.T) *stand {
	t.Helper()
	s := newStand(t)
	s.newStaff(t, "Olaf")
	return s
}

// TestMeetsLostRight: staff loses the right at the same moment as the access ends by
// their own hand, ends by the job, or begins. Whichever comes second waits for the
// first; there is no deadlock, both succeed or the approval is refused, and in either
// order no access is left. Only an approval after a forced sign-out starts one: nothing
// has been taken away for good, and the person has to sign in again.
func TestMeetsLostRight(t *testing.T) {
	ctx := context.Background()
	for name, op := range map[string]struct {
		ready func(*stand, *testing.T, ...func(*NewRequest)) Request
		do    func(s *stand, r Request) error
		late  map[string]error // the answers when the right is lost first
	}{
		"end": {(*stand).active, func(s *stand, r Request) error {
			_, err := s.svc.End(ctx, principal.Principal{UserID: s.staff}, r.ID)
			return err
		}, nil},
		"approve": {(*stand).waiting, func(s *stand, r Request) error {
			_, err := s.svc.Approve(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, map[string]error{"disabled": ErrNoOwnOrg, "no admin": ErrNotAdmin}},
		"revoke": {(*stand).active, func(s *stand, r Request) error {
			_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, nil},
	} {
		for way, lose := range losses {
			check := func(t *testing.T, s *stand, r Request) {
				t.Helper()
				_, err := s.ids.Membership(ctx, s.a.ID, s.staff)
				require.Error(t, err, "at once")
				require.NoError(t, s.svc.Expire(ctx))
				assert.Zero(t, s.members(t, r))
				assert.NotEqual(t, statusActive, s.now(t, r.ID).Status)
			}
			t.Run(name+" before "+way, func(t *testing.T) {
				s := newLossStand(t)
				r := op.ready(s, t)
				var done <-chan error
				s.svc.cfg.Identity = between{s.ids, func() {
					done = s.started(t, func() error { return s.system(func(tx pgx.Tx) error { return lose(s, tx) }) })
					assert.Empty(t, done, "it waits")
				}}
				require.NoError(t, op.do(s, r))
				require.NoError(t, <-done)
				s.svc.cfg.Identity = s.ids
				check(t, s, r)
			})
			t.Run(way+" before "+name, func(t *testing.T) {
				s := newLossStand(t)
				r := op.ready(s, t)
				var done <-chan error
				require.NoError(t, s.system(func(tx pgx.Tx) error {
					err := lose(s, tx)
					done = s.started(t, func() error { return op.do(s, r) })
					assert.Empty(t, done, "it waits")
					return err
				}))
				require.ErrorIs(t, <-done, op.late[way])
				if name == "approve" && way == "signed out" {
					assert.Equal(t, 1, s.members(t, r))
					return
				}
				check(t, s, r)
			})
		}
	}
}

// TestLostRightMeetsOrgDeletion: staff loses the right at the same moment as the
// customer's organization is marked for deletion, which signs everybody out there. They
// need no lock of each other, in either order.
func TestLostRightMeetsOrgDeletion(t *testing.T) {
	remove := func(s *stand, signOut func(context.Context, pgx.Tx, uuid.UUID) error) error {
		admin := one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'")
		life := orglife.NewLifecycle(s.pool, orglife.NewStores(nil, nil, "disk", http.DefaultClient, nil),
			func(context.Context) ([]recordings.Window, error) { return nil, nil }, signOut, slog.New(slog.DiscardHandler))
		_, err := life.DeleteByAdmin(context.Background(), principal.Principal{UserID: admin, OrgID: s.home, InstanceAdmin: true}, s.a.ID)
		return err
	}
	for way, lose := range losses {
		check := func(t *testing.T, s *stand, r Request) {
			t.Helper()
			require.NoError(t, s.svc.Expire(t.Context()))
			assert.Zero(t, s.members(t, r))
			assert.Equal(t, "ended", s.now(t, r.ID).Status)
			assert.Equal(t, "pending_deletion", one[string](t, s, "SELECT state FROM organization WHERE id = $1", s.a.ID))
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM user_session WHERE org_id = $1", s.a.ID))
		}
		ready := func(t *testing.T) (*stand, Request) {
			t.Helper()
			s := newLossStand(t)
			r := s.active(t)
			s.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
				SELECT x.h::bytea, $1, x.org, now() + interval '1 hour' FROM (VALUES ('x', $2::uuid), ('y', $3::uuid)) x(h, org)`, s.staff, s.a.ID, s.home)
			return s, r
		}
		t.Run("deletion before "+way, func(t *testing.T) {
			s, r := ready(t)
			require.NoError(t, remove(s, func(ctx context.Context, tx pgx.Tx, org uuid.UUID) error {
				if err := s.ids.RevokeOrgSessions(ctx, tx, org); err != nil {
					return err
				}
				return <-s.started(t, func() error { return s.system(func(tx pgx.Tx) error { return lose(s, tx) }) })
			}))
			check(t, s, r)
		})
		t.Run(way+" before deletion", func(t *testing.T) {
			s, r := ready(t)
			require.NoError(t, s.system(func(tx pgx.Tx) error {
				if err := lose(s, tx); err != nil {
					return err
				}
				return <-s.started(t, func() error { return remove(s, s.ids.RevokeOrgSessions) })
			}))
			check(t, s, r)
		})
	}
}

// TestLostRightMeetsAccountDeletion: the account of staff, a plain member at home, is
// deleted while home disables them or signs them out.
func TestLostRightMeetsAccountDeletion(t *testing.T) {
	for _, c := range [][2]string{{"deletion", "disabled"}, {"disabled", ""}, {"deletion", "signed out"}, {"signed out", ""}} {
		first, way := c[0], cmp.Or(c[1], c[0])
		t.Run(first+" first, "+way, func(t *testing.T) {
			s := newLossStand(t)
			r := s.active(t)
			s.exec(t, "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2", s.home, s.staff)
			email := s.emailOf(t, s.staff)
			remove := func() error {
				return s.system(func(tx pgx.Tx) error { _, err := s.ids.DeleteUser(context.Background(), tx, email); return err })
			}
			lose := func() error { return s.system(func(tx pgx.Tx) error { return losses[way](s, tx) }) }
			var done <-chan error
			if first == "deletion" {
				s.endAccounts(func(ctx context.Context, tx pgx.Tx, user uuid.UUID) error {
					err := s.svc.AccountDeleted(ctx, tx, user)
					done = s.started(t, lose)
					return err
				})
				require.NoError(t, remove())
				require.ErrorContains(t, <-done, "member not found")
			} else {
				require.NoError(t, s.system(func(tx pgx.Tx) error {
					err := losses[way](s, tx)
					done = s.started(t, remove)
					assert.Empty(t, done, "it waits")
					return err
				}))
				require.NoError(t, <-done)
			}
			assert.Equal(t, "ended", s.now(t, r.ID).Status)
			assert.Zero(t, one[int](t, s, "SELECT count(*) FROM users WHERE id = $1", s.staff))
		})
	}
}
