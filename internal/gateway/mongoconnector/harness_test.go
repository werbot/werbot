package mongoconnector

import (
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/encoding/protojson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// marker is the password of the fake databases' accounts; tests check it
// never leaks.
const marker = "werbot-mongo-secret-5b2e"

func tcpDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func passwordSecret(pw string) gateway.Secret {
	return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(pw)}
}

// startDB is a fake database with the accounts app and agent of password marker.
func startDB(t *testing.T, o mongotest.Options) *mongotest.DB {
	t.Helper()
	if o.Users == nil {
		o.Users = map[string]string{"app": marker, "agent": marker}
	}
	return mongotest.Start(t, o)
}

// configOf is the plaintext config of db as app.
func configOf(t testing.TB, db *mongotest.DB) *mongodbv1.Config {
	t.Helper()
	host, port, err := net.SplitHostPort(db.Addr)
	require.NoError(t, err)
	p, err := strconv.Atoi(port)
	require.NoError(t, err)
	return &mongodbv1.Config{Host: host, Port: uint32(p), TlsMode: "disable", Username: "app", AgentUsername: "agent"} //nolint:gosec // a listener port
}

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

// testPDP decides with rule (nil allows) and records every request.
type testPDP struct {
	mu   sync.Mutex
	rule func(gateway.AccessRequest) gateway.Decision
	reqs []gateway.AccessRequest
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

func (*testPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true, TextDependent: true}
}

// denyClasses denies every operation of one of classes and allows the rest.
func denyClasses(classes ...string) *testPDP {
	return &testPDP{rule: func(r gateway.AccessRequest) gateway.Decision {
		for _, c := range r.Classes {
			if slices.Contains(classes, c) {
				return gateway.Decision{Reasons: []string{"rule:r"}}
			}
		}
		return gateway.Decision{Allow: true}
	}}
}

// gwOpts configure the sessions of a gateway listener.
type gwOpts struct {
	db     *mongotest.DB
	config *mongodbv1.Config // nil: configOf(db)
	cfg    func(*mongodbv1.Config)
	hooks  gateway.SessionHooks
	secret *gateway.Secret // nil: password marker
	dial   dialer          // nil: tcp
}

// gw serves each connection to addr as one session of Connector.
type gw struct {
	addr string
	rec  *memRecording
	errs chan error
}

func listenGW(t *testing.T, o gwOpts) *gw {
	t.Helper()
	cfg := o.config
	if cfg == nil {
		cfg = configOf(t, o.db)
	}
	if o.cfg != nil {
		o.cfg(cfg)
	}
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	secret := passwordSecret(marker)
	if o.secret != nil {
		secret = *o.secret
	}
	dial := o.dial
	if dial == nil {
		dial = tcpDial
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := &gw{addr: ln.Addr().String(), rec: &memRecording{}, errs: make(chan error, 64)}
	res := gateway.Resource{ID: uuid.New(), Name: "docs", Type: "mongodb", Config: raw}
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), o.hooks))
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				s := &gateway.Session{Resource: res, Secret: secret, Dial: dial, Stream: nc, Recording: g.rec}
				g.errs <- Connector{}.Serve(ctx, s)
			})
		}
	})
	t.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return g
}

// conn is a client connection to the gateway.
func (g *gw) conn(t *testing.T) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", g.addr)
	require.NoError(t, err)
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { _ = nc.Close() })
	return nc
}

// serveErr is what the next session's Serve returned, within 5 seconds.
func (g *gw) serveErr(t *testing.T) error {
	t.Helper()
	select {
	case err := <-g.errs:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
		return nil
	}
}

// entries are the querylog lines of the sessions that ended.
func (g *gw) entries() []dbproxy.Entry { return g.rec.all() }

// closeAndEntries closes nc, waits for its session and returns the querylog.
func (g *gw) closeAndEntries(t *testing.T, nc net.Conn) []dbproxy.Entry {
	t.Helper()
	_ = nc.Close()
	_ = g.serveErr(t)
	return g.entries()
}

// run sends cmd with requestID id on nc and returns the reply body.
func run(t *testing.T, nc net.Conn, id int32, cmd bson.D) bson.Raw {
	t.Helper()
	r, err := mongotest.Command(nc, id, cmd)
	require.NoError(t, err)
	return r
}

// errmsg is the errmsg of a reply with ok 0 and code, "" when it is not one.
func errmsg(t *testing.T, r bson.Raw, code int32) string {
	t.Helper()
	ok, _ := r.Lookup("ok").AsFloat64OK()
	c, _ := r.Lookup("code").AsInt64OK()
	require.Equal(t, []any{0.0, int64(code)}, []any{ok, c}, r.String())
	return stringOf(r, "errmsg")
}

func okReply(t *testing.T, r bson.Raw) {
	t.Helper()
	ok, _ := r.Lookup("ok").AsFloat64OK()
	require.Equal(t, 1.0, ok, r.String())
}

// entryOf is the querylog line of a command named name.
func entryOf(t *testing.T, es []dbproxy.Entry, name string) dbproxy.Entry {
	t.Helper()
	for _, e := range es {
		if strings.HasPrefix(e.Text, `{"`+name+`"`) {
			return e
		}
	}
	t.Fatalf("no querylog line of %s in %d lines", name, len(es))
	return dbproxy.Entry{}
}
