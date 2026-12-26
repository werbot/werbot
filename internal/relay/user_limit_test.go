package relay

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// everyKind opens each kind of stream for a person.
var everyKind = map[string]func(r *Relay, p principal.Principal) error{
	"terminal": func(r *Relay, p principal.Principal) error {
		_, err := r.Terminal(context.Background(), p, "web1", 80, 24)
		return err
	},
	"live view": func(r *Relay, p principal.Principal) error {
		_, err := r.Observe(context.Background(), p, uuid.New())
		return err
	},
	"moderation": func(r *Relay, p principal.Principal) error {
		_, err := r.Moderate(context.Background(), p, uuid.New(), uuid.New())
		return err
	},
	"ssh": func(r *Relay, p principal.Principal) error {
		_, err := r.Open(context.Background(), p, uuid.New())
		return err
	},
	"agent command": func(r *Relay, p principal.Principal) error {
		_, err := r.Exec(context.Background(), agentOf(p), "web1", "id", nil)
		return err
	},
	"agent stream": func(r *Relay, p principal.Principal) error {
		_, err := r.Stream(context.Background(), agentOf(p), "db1", "")
		return err
	},
}

// agentOf is an agent run whose sponsor is p.
func agentOf(p principal.Principal) principal.Principal {
	p.AgentID, p.RunID = new(uuid.New()), new(uuid.New())
	return p
}

// The 251st stream of one person is refused, whatever its kind and in whichever
// organization, before a ticket exists; another person still gets in.
func TestUserLimit(t *testing.T) {
	t.Parallel()
	noTicket := errors.New("no ticket")
	for name, open := range everyKind {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, spy := idleRelay(t, noTicket)
			alice, bob := principal.Principal{UserID: uuid.New(), OrgID: uuid.New()}, principal.Principal{UserID: uuid.New(), OrgID: uuid.New()}
			for i := range 250 {
				require.NotErrorIs(t, open(r, alice), ErrUserLimit, "a place for stream %d", i+1)
				require.NoError(t, r.acquire(slot{[]string{slotWeb, slotSSH}[i%2], alice.UserID}))
			}
			issued := len(spy.list())
			require.ErrorIs(t, open(r, alice), ErrUserLimit)
			alice.OrgID = uuid.New()
			err := open(r, alice)
			require.ErrorIs(t, err, ErrUserLimit, "another organization")
			require.NotErrorIs(t, err, ErrLimit)
			assert.Len(t, spy.list(), issued, "no ticket for a refused stream")

			require.NotErrorIs(t, open(r, bob), ErrUserLimit)
			assert.Greater(t, len(spy.list()), issued, "the stream of another person gets to its ticket")
			assert.EqualValues(t, 2, rejected(t, r, "user_limit"))
			assert.Zero(t, rejected(t, r, "limit"))
			assert.EqualValues(t, 250, streams(t, r))
			assert.Equal(t, map[uuid.UUID]int{alice.UserID: 250}, r.users)
		})
	}
}

// Opens at the same time do not exceed the limit, and every place comes back.
func TestUserLimitAtOnce(t *testing.T) {
	t.Parallel()
	r, _ := idleRelay(t, nil)
	r.maxUserStreams = 10
	sl := slot{slotWeb, uuid.New()}
	var got atomic.Int64
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if r.acquire(sl) == nil {
				got.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 10, got.Load())
	for range 10 {
		wg.Go(func() { r.release(sl) })
	}
	wg.Wait()
	assert.Empty(t, r.users)
	assert.Zero(t, streams(t, r))
}

// The place comes back on every way out: after two of each the only one is free.
func TestUserLimitReleased(t *testing.T) {
	const terminal = "/api/terminal?resource=db"
	cl, spy, g := wsRelay(t, func(r *Relay) {
		r.maxUserStreams, r.awaitTimeout, r.ping = 1, 500*time.Millisecond, 100*time.Millisecond
	})
	r := cl.rs[0]
	srv := serveWS(t, r, &member)
	for name, leave := range map[string]func(t *testing.T){
		"gateway ends it": func(t *testing.T) {
			ws := mustDial(t, srv, terminal)
			require.NoError(t, peer(t, g).Close(ReasonClosed))
			closed(t, ws)
		},
		"browser leaves": func(t *testing.T) {
			ws := mustDial(t, srv, terminal)
			peer(t, g)
			require.NoError(t, ws.CloseNow())
		},
		"browser does not answer": func(t *testing.T) {
			mustDial(t, srv, terminal)
			peer(t, g)
		},
		"gateway does not answer": func(t *testing.T) {
			for len(g.ids) > 0 {
				<-g.ids
			}
			g.via.Store(nil)
			closed(t, mustDial(t, srv, terminal))
			take(t, g.ids)
			g.via.Store(r)
		},
		"no ticket": func(t *testing.T) {
			spy.err = errors.New("broken")
			closed(t, mustDial(t, srv, terminal))
			spy.err = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 2 {
				leave(t)
				drained(t, r)
			}
			ws := mustDial(t, srv, terminal)
			gw := peer(t, g)
			go func() { _, _, _ = ws.Read(context.Background()) }() // answers pings
			code, reason := closed(t, mustDial(t, srv, terminal))
			assert.Equal(t, [2]any{websocket.StatusCode(4008), "user_limit"}, [2]any{code, reason}, "it is one place, not more")
			require.NoError(t, gw.Close(ReasonClosed))
			drained(t, r)
			assert.Empty(t, r.users)
		})
	}
}

// A stream that two replicas join takes one place of its person on each, so that
// nobody fills the replica of a gateway through the others.
func TestUserLimitBridge(t *testing.T) {
	c := newCluster(t, 3, func(_ int, r *Relay) { r.maxUserStreams, r.awaitTimeout = 1, time.Second })
	client, other, bridge := c.rs[0], c.rs[1], c.rs[2]
	g := startGateway(t, c, bridge)
	remote, err := client.Terminal(context.Background(), member, "web1", 80, 24)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int{member.UserID: 1}, client.users)
	assert.Equal(t, map[uuid.UUID]int{member.UserID: 1}, bridge.users)

	_, err = other.Terminal(context.Background(), member, "web1", 80, 24)
	require.ErrorIs(t, err, ErrAwaitTimeout, "no second bridge")
	require.ErrorIs(t, take(t, g.results), ErrUserLimit)
	_, err = bridge.Terminal(context.Background(), member, "web1", 80, 24)
	require.ErrorIs(t, err, ErrUserLimit)
	bob, err := other.Terminal(context.Background(), principal.Principal{UserID: uuid.New()}, "web1", 80, 24)
	require.NoError(t, err, "another person gets a bridge")

	require.NoError(t, remote.Close(ReasonClosed))
	require.NoError(t, bob.Close(ReasonClosed))
	require.NoError(t, take(t, g.results))
	require.NoError(t, take(t, g.results))
	drained(t, c.rs...)
	assert.Empty(t, bridge.users)
}

// A person at the own limit hears of it also when the replica is full.
func TestUserLimitOnFullReplica(t *testing.T) {
	t.Parallel()
	r, _ := idleRelay(t, nil)
	r.maxStreams, r.maxUserStreams = 1, 1
	sl := slot{slotWeb, uuid.New()}
	require.NoError(t, r.acquire(sl))
	require.ErrorIs(t, r.acquire(sl), ErrUserLimit)
	require.ErrorIs(t, r.acquire(slot{slotWeb, uuid.New()}), ErrLimit)
}

// Two clients with one unspent moderate ticket: the second is refused at once,
// the first keeps its wait, and no place is lost.
func TestSameModerateTicketTwice(t *testing.T) {
	c := newCluster(t, 1, func(_ int, r *Relay) { r.awaitTimeout = time.Second })
	r := c.rs[0]
	g := startGateway(t, c, nil)
	session := uuid.New()
	tk := c.tk.addModerate(member.UserID, session, r.ID())
	first := make(chan error, 1)
	go func() { _, err := r.Moderate(context.Background(), member, session, tk); first <- err }()
	take(t, g.ids)
	_, err := r.Moderate(context.Background(), member, session, tk)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	require.ErrorIs(t, take(t, first), ErrAwaitTimeout)
	drained(t, r)
}
