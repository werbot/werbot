package supportaccess

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// starter does what a gateway asks for staff in one organization, on servers of its own:
// it starts sessions, or asks the approvers about commands.
type starter struct {
	servers []*session.Service
	access  []*access.Service
	start   session.Start
	run     uuid.UUID          // of an agent of staff there
	call    func(int) starting // by the number of the worker
	done    atomic.Int64
}

type starting func(ctx context.Context, n int) error

// ttls are the settings of the approvals.
type ttls struct{}

func (ttls) AccessSettings(context.Context, uuid.UUID) (access.Settings, error) {
	return access.Settings{GrantDefaultTTL: time.Hour, GrantMaxTTL: time.Hour, RequestPendingTTL: time.Hour, CommandApprovalTTL: time.Hour}, nil
}

// newStarter has a gateway in org and a server for each pool.
func (s *stand) newStarter(t *testing.T, org uuid.UUID, servers ...*pgxpool.Pool) *starter {
	t.Helper()
	name := uuid.NewString()
	gw := dbtest.Gateway(t, s.pool, org, name)
	w := &starter{start: session.Start{OrgID: org, UserID: s.staff, ResourceID: dbtest.Resource(t, s.pool, org, name, nil),
		GatewayID: gw, InstanceID: dbtest.Instance(t, s.pool, org, gw), ClientIP: netip.MustParseAddr("10.0.0.1")}}
	for _, pool := range servers {
		w.servers = append(w.servers, session.New(pool))
		w.access = append(w.access, access.New(pool, &dbtest.Mails{}, ttls{}, access.Config{WebURL: "https://w.example.test"}))
	}
	w.run = dbtest.AgentRun(t, s.pool, org, dbtest.Agent(t, s.pool, org, s.staff, name), 1<<30, 1<<30)
	w.call = func(int) starting { return w.one }
	return w
}

// asked asks about a command that nobody has asked about before.
func (w *starter) asked(ctx context.Context, n int) (uuid.UUID, error) {
	a, err := w.access[n%len(w.access)].RequestCommandApproval(ctx, access.CommandApprovalInput{OrgID: w.start.OrgID, UserID: w.start.UserID,
		ResourceID: w.start.ResourceID, InstanceID: w.start.InstanceID, Command: "rm -rf " + uuid.NewString(), Classes: []string{"destructive"}})
	return a.ID, err
}

func (w *starter) asks(ctx context.Context, n int) error { _, err := w.asked(ctx, n); return err }

// byAgent is one that an agent of staff starts: the guard locks its run.
func (w *starter) byAgent(ctx context.Context, n int) error {
	st := w.start
	st.AgentRunID = &w.run
	st.Guard = func(ctx context.Context, tx pgx.Tx) error {
		return agentic.New(nil, nil, agentic.Config{}).CountAction(ctx, tx, agentic.ActionInput{OrgID: w.start.OrgID, RunID: w.run, UserID: w.start.UserID})
	}
	return w.signedIn(ctx, n, st)
}

func (w *starter) one(ctx context.Context, n int) error { return w.signedIn(ctx, n, w.start) }

// signedIn starts st for a person who has signed in now. The policy lets one of eight
// in: the others leave after the first transaction, as a client does that closes the
// channel before the answer.
func (w *starter) signedIn(ctx context.Context, n int, st session.Start) error {
	svc := w.servers[n%len(w.servers)]
	at, err := svc.Now(ctx)
	if err != nil {
		return err
	}
	st.AuthAt = at
	st.Support = func(context.Context) error {
		if n%8 != 0 {
			return apperr.ErrPermissionDenied
		}
		return nil
	}
	_, err = svc.Start(ctx, st)
	return err
}

// flood makes the calls with floodWorkers at once until stop, which waits for them.
// They may be refused, but the database refuses none of them: no deadlock, no timeout.
func (w *starter) flood(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	for i := range floodWorkers {
		workers.Go(func() {
			call := w.call(i)
			for n := i; ctx.Err() == nil; n++ {
				err := call(ctx, n)
				if pg := (*pgconn.PgError)(nil); ctx.Err() == nil && errors.As(err, &pg) {
					assert.NoError(t, err)
				}
				w.done.Add(1)
			}
		})
	}
	require.Eventually(t, func() bool { return w.done.Load() > floodWorkers }, 20*time.Second, time.Millisecond, "control: the calls go on")
	return func() { cancel(); workers.Wait() }
}

// server is the pool of another server with n connections.
func (s *stand) server(t *testing.T, n int32) *pgxpool.Pool {
	t.Helper()
	cfg := s.pool.Config()
	cfg.MaxConns = n
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// linger makes each new session and approval keep the locks of its transaction for
// 50 ms, so that the calls overlap on a slow host as on a fast one.
func (s *stand) linger(t *testing.T) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), `CREATE FUNCTION linger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN PERFORM pg_sleep(0.05); RETURN NULL; END';
		CREATE TRIGGER linger AFTER INSERT ON session FOR EACH ROW EXECUTE FUNCTION linger();
		CREATE TRIGGER linger AFTER INSERT ON approval FOR EACH ROW EXECUTE FUNCTION linger()`)
	require.NoError(t, err)
}

// TestStartsDoNotHoldUpTheEnd: staff cannot keep anybody from ending the access by
// session starts that overlap, on two servers, however many it makes at once. After the
// end not one more session starts, also of the starts that waited beside it, and
// those that are open are asked to end.
func TestStartsDoNotHoldUpTheEnd(t *testing.T) {
	inTx := func(fn func(s *stand, tx pgx.Tx) error) func(context.Context, *stand, Request) error {
		return func(_ context.Context, s *stand, _ Request) error {
			return s.system(func(tx pgx.Tx) error { return fn(s, tx) })
		}
	}
	for name, c := range map[string]struct {
		end  func(ctx context.Context, s *stand, r Request) error
		asks bool // it asks the open sessions to end itself, not by the job
	}{
		"revoke": {func(ctx context.Context, s *stand, r Request) error {
			_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
			return err
		}, true},
		"disabled by the customer": {inTx(func(s *stand, tx pgx.Tx) error {
			return s.ids.Deprovision(context.Background(), tx, s.a.ID, s.staff, identity.ReasonSCIM, "scim:1")
		}), true},
		"disabled at home":   {inTx(losses["disabled"]), false},
		"signed out at home": {inTx(losses["signed out"]), false},
		"no admin any more":  {inTx(losses["no admin"]), false},
		"password reset":     {func(_ context.Context, s *stand, _ Request) error { return s.resetPassword(t) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLossStand(t)
			s.linger(t)
			r := s.active(t)
			w := s.newStarter(t, s.a.ID, s.server(t, floodWorkers/2), s.server(t, floodWorkers/2))
			defer w.flood(t)()
			const sessions = "SELECT count(*) FROM session WHERE support_request_id = $1"
			require.Eventually(t, func() bool { return one[int](t, s, sessions, r.ID) > 0 }, 20*time.Second, time.Millisecond, "control: sessions have started")

			ended := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
			defer cancel()
			begin := time.Now()
			go func() { ended <- c.end(ctx, s, r) }()
			select {
			case err := <-ended:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatalf("no end within %v, the access is %s", revokeWithin, s.now(t, r.ID).Status)
			}
			took := time.Since(begin)
			t.Logf("the end took %v beside %d starts", took, w.done.Load())

			open := one[int](t, s, sessions, r.ID)
			after := w.done.Load()
			require.Eventually(t, func() bool { return w.done.Load() > after+3*floodWorkers }, 20*time.Second, time.Millisecond, "the starts went on")
			assert.Equal(t, open, one[int](t, s, sessions, r.ID), "no session starts after the end")
			left := func() int { return one[int](t, s, sessions+" AND terminate_requested_at IS NULL", r.ID) }
			if !c.asks || name == "revoke" && took >= cleanUpWait { // Revoke leaves to the job what it did not do in time
				require.Eventually(t, func() bool { return s.svc.Expire(t.Context()) == nil && left() == 0 }, 20*time.Second, 10*time.Millisecond)
			}
			assert.Zero(t, left(), "the open ones are asked to end")
		})
	}
}

// TestEndGetsAConnection: the starts that wait for the end hold connections of the
// server that ends the access, more than it has, and the end goes through.
func TestEndGetsAConnection(t *testing.T) {
	s := newStand(t)
	s.linger(t)
	r := s.active(t)
	small := s.server(t, 3)
	cfg := s.svc.cfg
	cfg.Pool = small
	w := s.newStarter(t, s.a.ID, small)
	stop := w.flood(t)
	defer stop()

	ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
	defer cancel()
	begin := time.Now()
	got, err := New(cfg).Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
	require.NoError(t, err)
	t.Logf("Revoke took %v beside %d starts", time.Since(begin), w.done.Load())
	assert.Equal(t, "revoked", got.Status)
	assert.Zero(t, s.letIn(t, r))
	stop()
	s.cleaned(t, r)
}

// TestAsksDoNotHoldUpTheEnd: nor by commands that need an approval, each another one,
// whether an owner ends the access or staff does it itself at the same time.
func TestAsksDoNotHoldUpTheEnd(t *testing.T) {
	s := newStand(t)
	s.linger(t)
	r := s.active(t)
	w := s.newStarter(t, s.a.ID, s.server(t, floodWorkers/2), s.server(t, floodWorkers/2))
	w.call = func(int) starting { return w.asks }
	defer w.flood(t)()
	require.Eventually(t, func() bool {
		return one[int](t, s, "SELECT count(*) FROM approval WHERE requester_user_id = $1", s.staff) > 0
	}, 20*time.Second, time.Millisecond, "control: somebody is asked")

	ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
	defer cancel()
	begin := time.Now()
	ended := make(chan error, 1)
	go func() { _, err := s.svc.End(ctx, principal.Principal{UserID: s.staff}, r.ID); ended <- err }()
	_, err := s.svc.Revoke(ctx, owner(s.a.ID, s.a.Owner), r.ID)
	t.Logf("Revoke took %v beside %d calls", time.Since(begin), w.done.Load())
	end := <-ended
	require.True(t, err == nil || end == nil && errors.Is(err, ErrNotActive), "the access is %s: %v", s.now(t, r.ID).Status, err)
	require.True(t, end == nil || err == nil && errors.Is(end, ErrNotActive), "%v", end)
	s.cleaned(t, r)
}

// TestFailedDeletionChangesNothing: a deletion of the account that gives up the wait for
// a session start leaves the account, the memberships and the access as they were, and
// the answer is that another try may get through.
func TestFailedDeletionChangesNothing(t *testing.T) {
	s := newLossStand(t)
	r := s.active(t)
	before, email := s.all(t), s.emailOf(t, s.staff)
	remove := func() error {
		return s.system(func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SET LOCAL statement_timeout = '300ms'"); err != nil {
				return err
			}
			_, err := s.ids.DeleteUser(t.Context(), tx, email)
			return err
		})
	}
	for name, held := range map[string]string{"account": "SELECT FROM users WHERE id = $1 FOR KEY SHARE",
		"membership": "SELECT FROM membership WHERE user_id = $1 AND support_request_id IS NOT NULL FOR KEY SHARE",
		"queue":      "SELECT pg_advisory_xact_lock_shared(support_end_queue(org_id, user_id)) FROM membership WHERE user_id = $1 AND support_request_id IS NOT NULL"} {
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), held, s.staff)
		require.NoError(t, err)
		err = remove()
		require.NoError(t, tx.Rollback(t.Context()))
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.Busy(err)), "%s: %v", name, err)
		assert.Equal(t, before, s.all(t), name)
		assert.Equal(t, r, s.now(t, r.ID), name)
		_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
		require.NoError(t, err, name)
		_, err = s.ids.Membership(t.Context(), s.home, s.staff)
		require.NoError(t, err, name)
	}
	require.NoError(t, remove(), "control: nobody holds it")
	assert.Zero(t, s.members(t, r))
}
