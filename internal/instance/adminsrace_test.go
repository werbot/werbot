package instance_test

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// racer is an instance admin with an organization of their own and a browser session.
type racer struct {
	werbottest.Tenant
	hc *http.Client
}

func (s stand) racer(t *testing.T) racer {
	t.Helper()
	tn := s.NewOrg(t, "racer")
	s.makeAdmin(t, tn.Owner)
	return racer{tn, s.ClientAs(t, tn, tn.Owner)}
}

// atOnce runs ops at the same time and returns their errors.
func atOnce(ops ...func() error) []error {
	errs, start := make([]error, len(ops)), make(chan struct{})
	var wg sync.WaitGroup
	for i, op := range ops {
		wg.Go(func() { <-start; errs[i] = op() })
	}
	close(start)
	wg.Wait()
	return errs
}

// TestRemoveInstanceAdminRaces: instance admins who take the right from each other at
// the same time, also beside the deletion of an account and of an organization, always
// leave somebody who can manage the installation. Of two exactly one stays. Nothing
// deadlocks, and an uninvolved organization keeps its rows.
func TestRemoveInstanceAdminRaces(t *testing.T) {
	const rounds = 40
	s := newStand(t)
	untouched := s.NewOrg(t, "b")
	// or session.end_lost ends its session after two minutes
	s.exec(t, "UPDATE gateway_instance SET last_seen_at = now() + interval '1 day' WHERE org_id = $1", untouched.ID)
	before := s.rows(t, untouched.ID)
	remove := func(by, of racer) func() error {
		return func() error { return s.remove(t, by.hc, of.Owner.String()) }
	}
	deleteUser := func(by, of racer) func() error {
		email := s.emailOf(t, of.Admin)
		return func() error {
			_, err := werbotv1connect.NewInstanceServiceClient(by.hc, s.URL).DeleteUser(t.Context(), connect.NewRequest(&werbotv1.DeleteUserRequest{Email: email}))
			return err
		}
	}
	deleteOrg := func(by, of racer) func() error {
		return func() error {
			_, err := werbotv1connect.NewInstanceServiceClient(by.hc, s.URL).DeleteOrganization(t.Context(),
				connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: of.ID.String()}))
			return err
		}
	}
	for name, c := range map[string]struct {
		ops   func(a, b, c racer) []func() error
		stay  int  // how many keep the right; 0: at least one
		third bool // c is an instance admin too
	}{
		"two":                    {ops: func(a, b, _ racer) []func() error { return []func() error{remove(a, b), remove(b, a)} }, stay: 1},
		"two beside a third one": {ops: func(a, b, _ racer) []func() error { return []func() error{remove(a, b), remove(b, a)} }, stay: 2, third: true},
		"three":                  {ops: func(a, b, c racer) []func() error { return []func() error{remove(a, b), remove(b, c), remove(c, a)} }, third: true},
		"each other and themselves": {ops: func(a, b, _ racer) []func() error {
			return []func() error{remove(a, a), remove(b, b), remove(a, b), remove(b, a)}
		}, stay: 1},
		"beside the deletion of an account": {ops: func(a, b, _ racer) []func() error {
			s.makeAdmin(t, b.Admin) // b.Admin and a are the only ones
			s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", b.Owner)
			return []func() error{remove(a, a), deleteUser(a, b)}
		}, stay: 1},
		"beside the deletion of an organization": {ops: func(a, b, _ racer) []func() error {
			return []func() error{remove(b, a), deleteOrg(a, b)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			done := 0
			for range rounds {
				a, b, third := s.racer(t), s.racer(t), s.racer(t)
				s.exec(t, "UPDATE users SET instance_admin = id IN ($1, $2) OR id = $3 AND $4", a.Owner, b.Owner, third.Owner, c.third)
				for _, err := range atOnce(c.ops(a, b, third)...) { // the victim of a deadlock (40P01) is CodeInternal
					if err == nil {
						done++
						continue
					}
					require.Contains(t, []connect.Code{connect.CodePermissionDenied, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeUnauthenticated},
						connect.CodeOf(err), "%v", err)
				}
				var remains bool
				require.NoError(t, dbx.System(t.Context(), s.Pool, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
					remains, err = orgstate.AdminRemains(t.Context(), tx, uuid.Nil, uuid.Nil)
					return err
				}))
				require.True(t, remains, "nobody can manage the installation")
				if c.stay > 0 {
					require.Equal(t, c.stay, s.count(t, "users WHERE instance_admin"))
				}
			}
			assert.GreaterOrEqual(t, done, rounds, "control: in every round one gets through")
			s.exec(t, "UPDATE users SET instance_admin = id = $1", s.OwnerID)
		})
	}
	assert.Equal(t, before, s.rows(t, untouched.ID))
}

// TestRemoveInstanceAdminLostRight: the caller loses the right while the call waits. The
// answer says so, and the other one keeps theirs.
func TestRemoveInstanceAdminLostRight(t *testing.T) {
	s := newStand(t)
	caller, target := s.racer(t), s.racer(t)
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // done on success
	require.NoError(t, orgstate.LockInstallation(t.Context(), held))
	done := make(chan error, 1)
	go func() { done <- s.remove(t, caller.hc, target.Owner.String()) }()
	login := dbtest.LoginPool(t, s.Pool)
	require.Eventually(t, func() bool {
		var waits bool
		return login.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query = 'SELECT FROM installation FOR UPDATE')`).Scan(&waits) == nil && waits
	}, 20*time.Second, 10*time.Millisecond)
	_, err = held.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", caller.Owner)
	require.NoError(t, err)
	require.NoError(t, held.Commit(t.Context()))
	assertCode(t, connect.CodePermissionDenied, "you are no longer an instance admin: permission denied", <-done, "the caller")
	assert.True(t, s.isAdmin(t, target.Owner))
	assert.Empty(t, s.events(t, nil))
}
