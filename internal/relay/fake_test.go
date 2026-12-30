package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/tlsca"
)

// fakeTickets issues tickets of one organization and gateway instance and
// spends each once, like session's ConsumeStreamTicket.
type fakeTickets struct {
	org, inst uuid.UUID
	mu        sync.Mutex
	m         map[uuid.UUID]Ticket
	err       error                                                                   // Create* fails with it when set
	pool      uuid.UUID                                                               // the only pool CheckRelay finds; zero: any
	checkErr  error                                                                   // CheckRelay fails with it when set
	left      func(ctx context.Context, p principal.Principal) (time.Duration, error) // SupportLeft; nil: an hour
}

func (f *fakeTickets) SupportLeft(ctx context.Context, p principal.Principal) (time.Duration, error) {
	if f.left == nil {
		return time.Hour, nil
	}
	return f.left(ctx, p)
}

func (f *fakeTickets) add(target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return uuid.Nil, uuid.Nil, f.err
	}
	id := uuid.New()
	f.m[id] = Ticket{ID: id, OrgID: f.org, InstanceID: f.inst, TargetServerID: target}
	return id, f.inst, nil
}

func (f *fakeTickets) CreateObserve(_ context.Context, _ principal.Principal, _, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	return f.add(target)
}

func (f *fakeTickets) CreateTerminal(_ context.Context, p principal.Principal, _ string, _, _ int, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	id, inst, err := f.add(target)
	if err == nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		t := f.m[id]
		t.UserID = p.UserID
		f.m[id] = t
	}
	return id, inst, err
}

func (f *fakeTickets) Consume(_ context.Context, id uuid.UUID) (Ticket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.m[id]
	if !ok {
		return Ticket{}, apperr.ErrNotFound
	}
	delete(f.m, id)
	return t, nil
}

// frame is one message of a memPipe; close != nil closes the stream.
type frame struct {
	data       []byte
	cols, rows int
	cmd        *gatewayv1.ModeratorCommand
	close      *string
}

// memPipe is one end of an in-memory stream; end tears the stream down like
// a finished RPC: pending frames are still read, then Read fails.
type memPipe struct {
	in, out chan frame
	gone    chan struct{}
	end     func()
	fail    *atomic.Bool // set: every write of both ends fails
	mu      sync.Mutex
	closed  bool
}

func memPair() (*memPipe, *memPipe) {
	ab, ba, gone, fail := make(chan frame, 64), make(chan frame, 64), make(chan struct{}), &atomic.Bool{}
	end := sync.OnceFunc(func() { close(gone) })
	return &memPipe{in: ba, out: ab, gone: gone, end: end, fail: fail}, &memPipe{in: ab, out: ba, gone: gone, end: end, fail: fail}
}

func (p *memPipe) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	var f frame
	select {
	case f = <-p.in:
	default:
		select {
		case f = <-p.in:
		case <-p.gone:
			select {
			case f = <-p.in: // the close frame came together with the end
			default:
				return nil, 0, 0, nil, io.ErrUnexpectedEOF
			}
		}
	}
	if f.close != nil {
		return nil, 0, 0, nil, CloseError{Reason: *f.close}
	}
	return f.data, f.cols, f.rows, f.cmd, nil
}

func (p *memPipe) put(f frame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.fail.Load() {
		return errPipeClosed
	}
	p.closed = f.close != nil
	select {
	case p.out <- f:
		return nil
	case <-p.gone:
		return io.ErrClosedPipe
	}
}

func (p *memPipe) Write(b []byte) error        { return p.put(frame{data: bytes.Clone(b)}) } // a real pipe sends before Write returns
func (p *memPipe) Resize(cols, rows int) error { return p.put(frame{cols: cols, rows: rows}) }
func (p *memPipe) Command(c *gatewayv1.ModeratorCommand) error {
	return p.put(frame{cmd: c})
}
func (p *memPipe) OnTaken(func(uint32)) {} // no test of the reports runs over it
func (p *memPipe) Close(reason string) error {
	if err := p.put(frame{close: &reason}); err != nil && !errors.Is(err, errPipeClosed) {
		return err
	}
	return nil
}

// fakeGateway hears werbot_stream_open of its instance, records the ticket
// ids and, when via is set, bridges each on via as its own caller.
type fakeGateway struct {
	tk      *fakeTickets
	via     atomic.Pointer[Relay]
	ids     chan uuid.UUID
	peers   chan *memPipe // the gateway ends of bridged streams
	results chan error    // what Bridge returned
}

func startGateway(t testing.TB, c *cluster, via *Relay) *fakeGateway {
	t.Helper()
	g := &fakeGateway{tk: c.tk, ids: make(chan uuid.UUID, 16), peers: make(chan *memPipe, 16), results: make(chan error, 16)}
	g.via.Store(via)
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = pgnotify.Listen(ctx, c.pool, map[string]func(string){pgnotify.StreamOpen: func(payload string) {
			inst, ticket, _ := strings.Cut(payload, ":")
			id, err := uuid.Parse(ticket)
			if inst != g.tk.inst.String() || err != nil {
				t.Errorf("stream open payload of another instance or malformed")
				return
			}
			via := g.via.Load() // before the id: a test that takes it may set via for the next ticket
			g.ids <- id
			if via != nil {
				g.bridge(via, id)
			}
		}}, sync.OnceFunc(func() { close(ready) }), func() {})
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-ready
	return g
}

// bridge runs Bridge on r for ticket id as the ticket's own gateway and
// returns the gateway end; the stream ends when Bridge returns.
func (g *fakeGateway) bridge(r *Relay, id uuid.UUID) *memPipe {
	gw, peer := memPair()
	g.peers <- peer
	go func() {
		err := r.Bridge(WithCaller(context.Background(), g.tk.org, g.tk.inst), id, gw)
		gw.end()
		g.results <- err
	}()
	return peer
}

// cluster is n started replicas on one database sharing a CA and tickets;
// tune runs on each before it starts.
type cluster struct {
	pool  *pgxpool.Pool
	sys   *pgxpool.Pool // werbot_system: test SQL
	ca    *tlsca.CA
	tk    *fakeTickets
	rs    []*Relay
	lns   []*countedListener // of rs
	stops []func() error
}

func newCluster(t testing.TB, n int, tune func(i int, r *Relay)) *cluster {
	t.Helper()
	pool, _ := dbtest.New(t)
	c := &cluster{pool: pool, sys: dbtest.SystemPool(t, pool), ca: newCA(t), tk: &fakeTickets{org: uuid.New(), inst: uuid.New(), m: map[uuid.UUID]Ticket{}}}
	for i := range n {
		r := newRelay(t, pool, c.ca)
		r.tickets = c.tk
		if tune != nil {
			tune(i, r)
		}
		c.rs = append(c.rs, r)
		r.cfg.InternalAddr = "127.0.0.1:0" // chosen at the bind: a port that was only looked up can be taken by then
		ln, err := r.Listen()
		require.NoError(t, err)
		r.cfg.InternalAddr, r.cfg.InternalURL = ln.Addr().String(), "https://"+ln.Addr().String()
		c.lns = append(c.lns, &countedListener{Listener: ln})
		c.stops = append(c.stops, startOn(t, r, c.lns[i]))
	}
	return c
}

// readData is the next frame of p, within wait; it must be data.
func readData(t *testing.T, p Pipe) string {
	t.Helper()
	f := nextFrame(t, p)
	require.Nil(t, f.close, "want data, got the end of the stream")
	require.Zero(t, f.cols, "want data, got a resize")
	return string(f.data)
}

// readClose reads p until it fails, within wait, and returns the close
// reason, "" when the stream ended without one.
func readClose(t *testing.T, p Pipe) string {
	t.Helper()
	return within(t, func() string { return closeReason(p) })
}

// closeReason reads p until it fails and returns the close reason, "" when
// the stream ended without one.
func closeReason(p Pipe) string {
	for {
		_, _, _, _, err := p.Read()
		if err == nil {
			continue
		}
		var r interface{ CloseReason() string }
		if errors.As(err, &r) {
			return r.CloseReason()
		}
		return ""
	}
}

func drained(t testing.TB, rs ...*Relay) {
	t.Helper()
	for _, r := range rs {
		require.Eventually(t, func() bool { return streams(t, r) == 0 }, 5*time.Second, 10*time.Millisecond, "every slot released")
	}
}

// syncBuffer is a log sink safe for concurrent handlers.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
