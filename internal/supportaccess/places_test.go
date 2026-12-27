package supportaccess

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// onePool is elsewhere with a server whose services share a pool: a vendor that does not
// answer the access requests to a and to the organization of staff, and somebody who
// keeps every removal of staff at home waiting.
type onePool struct {
	*elsewhere
	pool     *pgxpool.Pool
	ids      *identity.Service
	access   *access.Service
	resource map[uuid.UUID]uuid.UUID
	answers  chan struct{}   // closed: the vendor answers
	over     context.Context // of the test: a failed one must not hang
	release  func()          // the removals go on
}

func (o onePool) OnCreate(ctx context.Context, _ pgx.Tx, _ sdk.Approval) error {
	select {
	case <-o.answers:
		return nil
	case <-o.over.Done():
		return o.over.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newOnePool(t *testing.T, conns int32) onePool {
	t.Helper()
	o := onePool{elsewhere: newElsewhere(t, (*stand).active), answers: make(chan struct{}), over: t.Context(), resource: map[uuid.UUID]uuid.UUID{}}
	cfg := o.elsewhere.pool.Config()
	cfg.MaxConns = conns
	var err error
	o.pool, err = pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(o.pool.Close)
	o.ids = identity.New(o.pool, nil, identity.Config{WebURL: "https://w.example.test", Box: o.box, Logger: slog.New(slog.DiscardHandler)})
	none := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	o.ids.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: none, EndAgentRuns: none, TerminateSessions: session.New(o.pool).TerminateUserSessions})
	o.access = access.New(o.pool, &dbtest.Mails{}, accessSettings{}, access.Config{WebURL: "https://w.example.test"})
	o.access.AddHook(o, func(context.Context, uuid.UUID) bool { return true })
	for _, org := range []uuid.UUID{o.a.ID, o.home} {
		o.resource[org] = dbtest.Resource(t, o.sys, org, "box", nil)
		id := dbtest.Fixture{OrgID: org}.ApprovalPolicy(t, o.sys, "all", access.ModeManual, `{"resource_ids": ["`+o.resource[org].String()+`"]}`, `{"all_users": true}`, `{}`)
		o.exec(t, "UPDATE approval_policy SET break_glass = true WHERE id = $1", id)
	}
	o.release = o.hold(t, heldQueue, o.c)
	return o
}

// flood makes n calls of each kind at once: access requests and break-glass requests to
// both organizations, those at home by staff, their owner, and removals of staff there.
func (o onePool) flood(t *testing.T, n int) (wait func()) {
	t.Helper()
	olaf := o.olaf(t).UserID
	var calls sync.WaitGroup
	ask := func(p principal.Principal, breakGlass bool) {
		resource := o.resource[p.OrgID]
		calls.Go(func() {
			_, _ = o.access.CreateRequest(context.Background(), p, access.CreateRequestInput{ResourceID: &resource, Reason: "x", BreakGlass: breakGlass})
		})
	}
	for range n {
		for _, breakGlass := range []bool{false, true} {
			ask(owner(o.home, o.staff), breakGlass)
			ask(principal.Principal{UserID: dbtest.User(t, o.elsewhere.pool, o.a.ID, principal.RoleMember), OrgID: o.a.ID, Role: principal.RoleMember}, breakGlass)
		}
		calls.Go(func() { _ = o.ids.RemoveMember(principal.With(context.Background(), owner(o.home, olaf)), o.staff) })
	}
	return calls.Wait
}

// TestRevokeFindsConnection: an owner ends the access of staff on the smallest pool at
// once, however many requests wait for a vendor and however many removals for a lock, also
// those that staff makes as an owner at home.
func TestRevokeFindsConnection(t *testing.T) {
	o := newOnePool(t, 4)
	wait := o.flood(t, 8)
	require.Eventually(t, func() bool { return o.pool.Stat().AcquiredConns() == 3 }, 10*time.Second, 5*time.Millisecond, "control: one place of each kind is taken")
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, 3, o.pool.Stat().AcquiredConns())

	o.svc.cfg.Pool = o.pool
	begin := time.Now()
	got, err := o.svc.Revoke(t.Context(), owner(o.a.ID, o.a.Owner), o.inA.ID)
	require.NoError(t, err)
	assert.Equal(t, statusRevoked, got.Status)
	assert.Less(t, time.Since(begin), 4*time.Second, "the clean-up included, which may take 3")
	_, err = o.elsewhere.ids.Membership(t.Context(), o.a.ID, o.staff)
	require.Error(t, err, "nobody is let in any more")
	close(o.answers)
	o.release()
	wait()
}

// TestPlacesDoNotDeadlock: calls of all kinds at once on a pool of one connection and of
// the smallest size all end as soon as the vendor answers and the lock is free, and so
// does the end of the access among them.
func TestPlacesDoNotDeadlock(t *testing.T) {
	for _, conns := range []int32{1, 4} {
		o := newOnePool(t, conns)
		o.svc.cfg.Pool = o.pool
		wait := o.flood(t, 6)
		ended := make(chan error, 1)
		go func() {
			_, err := o.svc.Revoke(context.Background(), owner(o.a.ID, o.a.Owner), o.inA.ID)
			ended <- err
		}()
		time.Sleep(500 * time.Millisecond)
		close(o.answers)
		o.release()
		done := make(chan struct{})
		go func() { defer close(done); wait() }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			require.FailNow(t, "deadlock", "%d connections, %d taken", conns, o.pool.Stat().AcquiredConns())
		}
		require.NoError(t, <-ended)
		assert.Zero(t, o.pool.Stat().AcquiredConns())
	}
}

// TestRemovalBesideOtherOrganizations: owners of eight organizations repeat a removal and a
// change of a role, each of a member with an open request whose vendor does not answer.
// Another organization of the same replica removes a member meanwhile, every time and
// without waiting for long, though the replica has two places for such changes.
func TestRemovalBesideOtherOrganizations(t *testing.T) {
	o := newOnePool(t, 10)
	o.release()
	close(o.answers)
	held, err := dbtest.SystemPool(t, o.elsewhere.pool).Begin(t.Context())
	require.NoError(t, err)
	ctx, stop := context.WithCancel(context.Background())
	var others sync.WaitGroup
	defer func() { stop(); _ = held.Rollback(context.Background()); others.Wait() }()
	var closed []uuid.UUID
	for range 8 {
		org := dbtest.Org(t, o.elsewhere.pool)
		boss := principal.With(ctx, owner(org, dbtest.User(t, o.elsewhere.pool, org, principal.RoleOwner)))
		role, leaver := dbtest.User(t, o.elsewhere.pool, org, principal.RoleMember), dbtest.User(t, o.elsewhere.pool, org, principal.RoleMember)
		_, err := held.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id IN ($2, $3) FOR KEY SHARE", org, role, leaver)
		require.NoError(t, err)
		closed = append(closed, leaver)
		for _, change := range []func() error{
			func() error { return o.ids.UpdateMemberRole(boss, role, principal.RoleAdmin) },
			func() error { return o.ids.RemoveMember(boss, leaver) },
		} {
			others.Go(func() {
				for ctx.Err() == nil {
					_ = change()
				}
			})
		}
	}
	const out = "SELECT count(*) FROM membership WHERE user_id = ANY($1) AND disabled_reason = 'removed'"
	require.Eventually(t, func() bool {
		var n int
		return o.sys.QueryRow(t.Context(), out, closed).Scan(&n) == nil && n == len(closed)
	}, 30*time.Second, 20*time.Millisecond, "each of them is out, though the removals do not end")

	third := dbtest.Org(t, o.elsewhere.pool)
	boss := owner(third, dbtest.User(t, o.elsewhere.pool, third, principal.RoleOwner))
	for range 3 {
		leaver, begin := dbtest.User(t, o.elsewhere.pool, third, principal.RoleMember), time.Now()
		require.NoError(t, o.ids.RemoveMember(principal.With(t.Context(), boss), leaver))
		assert.Less(t, time.Since(begin), 5*time.Second)
	}
}
