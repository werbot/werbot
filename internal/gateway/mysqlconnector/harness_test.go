package mysqlconnector

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// memRecording keeps the querylog lines of a session.
type memRecording struct {
	mu      sync.Mutex
	entries []dbproxy.Entry
}

func (*memRecording) Output([]byte)               {}
func (*memRecording) Input([]byte)                {}
func (*memRecording) Resize(int, int)             {}
func (*memRecording) Marker(string)               {}
func (*memRecording) Close(context.Context) error { return nil }

func (m *memRecording) Event(v any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, v.(dbproxy.Entry))
	return nil
}

func (m *memRecording) all() []dbproxy.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.entries)
}

// testPDP decides with rule (nil allows) and records every request;
// textDependent turns the Guard's decision cache off.
type testPDP struct {
	mu            sync.Mutex
	rule          func(gateway.AccessRequest) gateway.Decision
	reqs          []gateway.AccessRequest
	textDependent bool
}

func (p *testPDP) Decide(r gateway.AccessRequest) gateway.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, r)
	if p.rule == nil {
		return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
	}
	return p.rule(r)
}

func (*testPDP) Version() string { return "v1" }

func (p *testPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true, TextDependent: p.textDependent}
}

func (p *testPDP) requests() []gateway.AccessRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

// last is the last request the PDP decided.
func (p *testPDP) last(t *testing.T) gateway.AccessRequest {
	t.Helper()
	r := p.requests()
	require.NotEmpty(t, r)
	return r[len(r)-1]
}

// gwOpts configure one served session.
type gwOpts struct {
	db       mysqltest.Options
	cfg      func(*mysqlv1.Config) // edits the resource config (database "app")
	hooks    gateway.SessionHooks
	clientDB string        // the database of the client's handshake
	on       *mysqltest.DB // the database to serve (nil: a new one of db)
	user     uuid.UUID     // the session's user
	resource uuid.UUID     // the resource's id (zero: a new one)
	dial     client.Dialer // the session's dialer (nil: tcp)
}

// gw is one session Connector serves over a pipe: cli is a go-mysql client
// logged in through it, raw the client's end of the stream.
type gw struct {
	db   *mysqltest.DB
	rec  *memRecording
	cli  *client.Conn
	raw  net.Conn
	done chan error
	once sync.Once
	err  error
	stop context.CancelFunc
}

func serveGW(t *testing.T, o gwOpts) *gw {
	t.Helper()
	g := &gw{db: o.on, rec: &memRecording{}, done: make(chan error, 1)}
	if g.db == nil {
		g.db = startDB(t, o.db)
	}
	cfg := configOf(t, g.db)
	cfg.Database = "app"
	if o.cfg != nil {
		o.cfg(cfg)
	}
	srvEnd, cliEnd := net.Pipe()
	g.raw = cliEnd
	s := testSession()
	s.User.ID = o.user
	if o.dial != nil {
		s.Dial = o.dial
	}
	s.Resource = gateway.Resource{ID: cmp.Or(o.resource, uuid.New()), Name: "mysql-test", Type: "mysql", Config: marshal(t, cfg)}
	s.Stream, s.Recording = srvEnd, g.rec
	ctx, cancel := context.WithCancel(gateway.WithHooks(t.Context(), o.hooks))
	g.stop = cancel
	go func() { g.done <- Connector{}.Serve(ctx, s) }()
	t.Cleanup(func() { cancel(); _ = cliEnd.Close(); _ = g.wait() })
	var err error
	g.cli, err = client.ConnectWithDialer(t.Context(), "tcp", "gateway", "anyone", "", o.clientDB,
		func(context.Context, string, string) (net.Conn, error) { return cliEnd, nil })
	require.NoError(t, err)
	return g
}

func marshal(t *testing.T, cfg *mysqlv1.Config) []byte {
	t.Helper()
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return raw
}

// wait is the result of Serve once it returned.
func (g *gw) wait() error {
	g.once.Do(func() { g.err = <-g.done })
	return g.err
}

// ended is the result of Serve, which must end within 5 seconds.
func (g *gw) ended(t *testing.T) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- g.wait() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
		return nil
	}
}

// cmd sends the raw command p and reads the first packet of the reply.
func (g *gw) cmd(t *testing.T, p ...byte) []byte {
	t.Helper()
	w := bufio.NewWriter(g.raw)
	require.NoError(t, writePacket(w, 0, p))
	require.NoError(t, w.Flush())
	return g.reply(t)
}

// reply reads one packet from the raw stream without buffering past it.
func (g *gw) reply(t *testing.T) []byte {
	t.Helper()
	var h [4]byte
	_, err := io.ReadFull(g.raw, h[:])
	require.NoError(t, err)
	p := make([]byte, packetLen(h[:]))
	_, err = io.ReadFull(g.raw, p)
	require.NoError(t, err)
	return p
}

// entries are the querylog lines of the ended session.
func (g *gw) entries(t *testing.T) []dbproxy.Entry {
	t.Helper()
	_ = g.cli.Close()
	_ = g.wait()
	return g.rec.all()
}

// errOf is the ERR packet p.
func errOf(t *testing.T, p []byte) *mysql.MyError {
	t.Helper()
	require.Equal(t, mysql.ERR_HEADER, p[0], "an ERR packet")
	code, state, msg, ok := parseErr(p)
	require.True(t, ok)
	return &mysql.MyError{Code: code, State: string(state), Message: string(msg)}
}

// denied is the gateway's refusal as the client reads it.
func deniedErr(msg string) *mysql.MyError {
	return &mysql.MyError{Code: 1227, State: "42000", Message: msg}
}

// le32 is v little-endian.
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// sent reports whether the database got the command q.
func sent(db *mysqltest.DB, q string) bool { return slices.Contains(db.Queries(), q) }
