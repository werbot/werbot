package relay

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// wantPlanLimit expects got to be the answer over the plan's limit.
func wantPlanLimit(t *testing.T, got answer) {
	t.Helper()
	assert.Equal(t, http.StatusTooManyRequests, got.status)
	assert.Equal(t, "plan limit reached: relay_connections\n", got.body)
	assert.Empty(t, got.header.Get("Retry-After"), "waiting does not help")
}

// hookTickets runs check before each CheckRelay and create before each
// CreateRelay, when set.
type hookTickets struct {
	Tickets
	check, create func(ctx context.Context) error
}

func (h *hookTickets) CheckRelay(ctx context.Context, p principal.Principal, poolID uuid.UUID) error {
	if h.check != nil {
		if err := h.check(ctx); err != nil {
			return err
		}
	}
	return h.Tickets.CheckRelay(ctx, p, poolID)
}

func (h *hookTickets) CreateRelay(ctx context.Context, p principal.Principal, poolID, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	if h.create != nil {
		if err := h.create(ctx); err != nil {
			return uuid.Nil, uuid.Nil, err
		}
	}
	return h.Tickets.CreateRelay(ctx, p, poolID, target)
}

// limitRig is one running replica with a gateway and a limit of max relays for
// each organization; the rate limit lets everything through.
type limitRig struct {
	r       *Relay
	tickets *hookTickets
	spy     *spyTickets
	g       *fakeGateway
	max     atomic.Int64
	admit   atomic.Pointer[admitFunc] // set: Config.Admit instead of max
	logs    syncBuffer
	stop    func() error // shuts the replica down
}

type admitFunc func(ctx context.Context) (int64, error)

func newLimitRig(t *testing.T, limit int64) *limitRig {
	t.Helper()
	l := &limitRig{}
	l.max.Store(limit)
	c, spy, g := wsRelay(t, func(r *Relay) {
		l.tickets = &hookTickets{Tickets: r.tickets}
		r.tickets, r.awaitTimeout = l.tickets, time.Second
		r.allow = func(context.Context, string, int) (bool, error) { return true, nil }
		r.log = slog.New(slog.NewTextHandler(&l.logs, nil))
		r.cfg.Admit = func(ctx context.Context, _ uuid.UUID) (int64, error) {
			if f := l.admit.Load(); f != nil {
				return (*f)(ctx)
			}
			return l.max.Load(), nil
		}
	})
	l.r, l.spy, l.g, l.stop = c.rs[0], spy, g, c.stops[0]
	return l
}

// liveSSH is an open relay with its gateway end.
type liveSSH struct {
	ws *websocket.Conn
	gw *memPipe
}

func (l *limitRig) open(t *testing.T, p *principal.Principal) liveSSH {
	t.Helper()
	ws := mustSSH(t, serveSSH(t, l.r, p), uuid.New())
	take(t, l.g.ids)
	return liveSSH{ws, peer(t, l.g)}
}

// end closes s from the side of the gateway.
func (s liveSSH) end(t *testing.T) {
	t.Helper()
	require.NoError(t, s.gw.Close(ReasonClosed))
	closed(t, s.ws)
}

// works sends data both ways.
func (s liveSSH) works(t *testing.T) {
	t.Helper()
	send(t, s.ws, websocket.MessageBinary, "up")
	assert.Equal(t, "up", readData(t, s.gw))
	require.NoError(t, s.gw.Write([]byte("down")))
	_, msg := recv(t, s.ws)
	assert.Equal(t, "down", msg)
}

// live is how many places the organization of cli has taken.
func (l *limitRig) live() int64 {
	l.r.mu.Lock()
	defer l.r.mu.Unlock()
	return l.r.sshOrgs[cli.OrgID]
}

// waitLive waits until n places are taken: the last bytes of a relay arrive
// before its handler ends.
func (l *limitRig) waitLive(t *testing.T, n int64) {
	t.Helper()
	require.Eventually(t, func() bool { return l.live() == n }, wait, 5*time.Millisecond, "%d places taken", n)
}

// waitNone waits until cli has no place, and no entry left in the count.
func (l *limitRig) waitNone(t *testing.T) {
	t.Helper()
	l.waitLive(t, 0)
	l.r.mu.Lock()
	defer l.r.mu.Unlock()
	assert.NotContains(t, l.r.sshOrgs, cli.OrgID)
}

// refused expects a new relay of cli to be over the limit.
func (l *limitRig) refused(t *testing.T) {
	t.Helper()
	wantPlanLimit(t, refusedSSH(t, serveSSH(t, l.r, &cli), uuid.NewString()))
}

// wantFree waits for every place of cli and then opens the full number; one
// more is refused.
func (l *limitRig) wantFree(t *testing.T) {
	t.Helper()
	l.waitNone(t)
	var open []liveSSH
	for range l.max.Load() {
		open = append(open, l.open(t, &cli))
	}
	l.refused(t)
	for _, s := range open {
		s.end(t)
	}
	l.waitNone(t)
	drained(t, l.r)
}

// TestRelayAdmitError: an open whose limit cannot be read is refused without
// the reason, which goes to the log, and takes no place.
func TestRelayAdmitError(t *testing.T) {
	l := newLimitRig(t, 1)
	l.wantFree(t) // positive control
	n, limited := len(l.spy.list()), rejected(t, l.r, "plan_limit")

	l.admit.Store(new(admitFunc(func(context.Context) (int64, error) { return 5, errors.New("db down") })))
	got := refusedSSH(t, serveSSH(t, l.r, &cli), uuid.NewString())
	assert.Equal(t, http.StatusServiceUnavailable, got.status)
	assert.Equal(t, "try again later\n", got.body)
	assert.Contains(t, l.logs.String(), "db down")
	assert.Len(t, l.spy.list(), n, "no pool lookup, no ticket")
	assert.Equal(t, limited, rejected(t, l.r, "plan_limit"), "not a refusal by the plan")

	l.admit.Store(nil)
	l.wantFree(t)
}

// TestRelayLimitConcurrent: of 20 opens that all pass the plan check at once
// with a limit of 10, 10 go through; another organization has its own places.
func TestRelayLimitConcurrent(t *testing.T) {
	l := newLimitRig(t, 10)
	var arrived sync.WaitGroup
	arrived.Add(20)
	l.admit.Store(new(admitFunc(func(context.Context) (int64, error) {
		arrived.Done()
		arrived.Wait()
		return 10, nil
	})))
	srv := serveSSH(t, l.r, &cli)
	statuses := make(chan int, 20)
	for range 20 {
		go func() {
			ws, res, err := dialSSH(t, srv, uuid.NewString(), sshIP) //nolint:bodyclose // websocket.Dial owns the body
			if err == nil {
				t.Cleanup(func() { _ = ws.CloseNow() })
			}
			if res == nil {
				statuses <- 0
				return
			}
			statuses <- res.StatusCode
		}()
	}
	got := map[int]int{}
	for range 20 {
		got[take(t, statuses)]++
	}
	require.Equal(t, map[int]int{http.StatusSwitchingProtocols: 10, http.StatusTooManyRequests: 10}, got)
	assert.EqualValues(t, 10, l.live())

	l.admit.Store(nil)
	for range 10 {
		take(t, l.g.ids)
		take(t, l.g.peers)
	}
	other := cli
	other.OrgID = uuid.New()
	l.open(t, &other).works(t)
}

// TestRelayLimitKeepsLive: a limit below the present use ends no relay, and
// only refuses new ones until enough have ended; those opened without a limit
// count. Another organization does not notice.
func TestRelayLimitKeepsLive(t *testing.T) {
	l := newLimitRig(t, 0)
	other := cli
	other.OrgID = uuid.New()
	first, second, third := l.open(t, &cli), l.open(t, &cli), l.open(t, &cli)

	l.max.Store(3)
	l.refused(t)
	l.max.Store(1)
	l.refused(t)
	for _, s := range []liveSSH{first, second, third} {
		s.works(t)
	}
	l.open(t, &other).works(t)
	third.end(t)
	l.waitLive(t, 2)
	l.refused(t)
	second.end(t)
	l.waitLive(t, 1)
	l.refused(t)
	first.works(t)
	first.end(t)
	l.waitLive(t, 0)
	l.open(t, &cli).works(t)
	l.refused(t)
}

// TestRelayLimitOrder: rate, token, pool id, plan, pool: a request gets the
// answer of the first check it fails, so nobody without a token learns about
// the plan and a full organization answers alike for every pool.
func TestRelayLimitOrder(t *testing.T) {
	l := newLimitRig(t, 1)
	own := uuid.New()
	l.spy.pool = own
	withToken, without := serveSSH(t, l.r, &cli), serveSSH(t, l.r, nil)
	unknown := refusedSSH(t, withToken, uuid.NewString())
	assert.Equal(t, http.StatusNotFound, unknown.status, "with a place left")

	mustSSH(t, withToken, own)
	peer(t, l.g)
	calls := len(l.spy.list())
	full := refusedSSH(t, withToken, own.String())
	wantPlanLimit(t, full)
	assert.Equal(t, full, refusedSSH(t, withToken, uuid.NewString()), "every pool answers alike")
	assert.Len(t, l.spy.list(), calls, "no pool lookup")
	assert.Equal(t, unknown, refusedSSH(t, withToken, "not-a-uuid"), "a malformed id comes before the plan")
	for _, pool := range []string{own.String(), uuid.NewString(), "not-a-uuid"} {
		got := refusedSSH(t, without, pool)
		assert.Equal(t, http.StatusUnauthorized, got.status, pool)
		assert.Equal(t, "unauthenticated\n", got.body, pool)
	}
	l.r.allow = func(context.Context, string, int) (bool, error) { return false, nil }
	got := refusedSSH(t, withToken, own.String())
	assert.Equal(t, "too many connections, try again later\n", got.body, "the rate comes first")
	assert.Equal(t, "60", got.header.Get("Retry-After"))
}
