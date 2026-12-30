package kubeproxy_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// execEnv is a session of alice whose requests come over one of its two entrances
// and whose commands open children.
type execEnv struct {
	*env
	kids *children
	at   target
	end  context.CancelCauseFunc // cuts the session, as the pipeline does
	up   *upstream
	mu   sync.Mutex    // of session at overConnect
	over chan struct{} // takes a value when a request ended, at overConnect when its session did
}

// entrance serves the session of e under ctx.
type entrance func(e *execEnv, t *testing.T, ctx context.Context)

// execEntrances are the ways of a client into a session: the TLS port of the https
// front and the stream of `werbot connect`, which has no deadlines.
var execEntrances = map[string]entrance{
	"front":  (*execEnv).overTLS,
	"stream": (*execEnv).overConnect,
}

// newExecEnv serves the session at in; the pod runs run.
func newExecEnv(t *testing.T, in entrance, run func(ctx context.Context, c *kubetest.Command) error) *execEnv {
	t.Helper()
	return newExecEnvOf(t, in, kubetest.Exec(run))
}

// newExecEnvOf is newExecEnv with a cluster that answers an exec with answer.
func newExecEnvOf(t *testing.T, in entrance, answer http.HandlerFunc) *execEnv {
	t.Helper()
	noNewGoroutines(t)
	e := &execEnv{env: newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: answer}}), kids: &children{}, over: make(chan struct{}, 100)}
	e.session.Child, e.session.Resource = e.kids.open, resource(t, e.cfg)
	e.up = &upstream{dial: e.session.Dial}
	e.session.Dial = e.up.connect
	ctx, end := context.WithCancelCause(gateway.WithHooks(context.WithoutCancel(t.Context()), e.hooks))
	e.end = end
	in(e, t, ctx)
	return e
}

// overTLS is overHTTP as kubectl speaks to the front.
func (e *execEnv) overTLS(t *testing.T, ctx context.Context) { //nolint:revive // t first, as in the other helpers
	t.Helper()
	e.http2 = true
	e.overHTTP(t, ctx)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: e.front.Certificate().Raw})
	e.at.cfg.CAData = ca
}

// overHTTP serves the handler of the session as the pipeline does: the context of a
// request ends with the session.
func (e *execEnv) overHTTP(t *testing.T, ctx context.Context) { //nolint:revive // t first, as in the other helpers
	t.Helper()
	t.Cleanup(func() { e.end(nil) })
	e.start(t, func(srv *http.Server) {
		h := srv.Handler
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() { e.over <- struct{}{} }()
			rctx, cancel := context.WithCancelCause(r.Context())
			defer cancel(nil)
			defer context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })()
			h.ServeHTTP(w, r.WithContext(rctx))
		})
	})
	e.at = target{e.front.URL, rest.Config{Proxy: noProxy}}
}

// overConnect serves each connection as a stream session of its own.
func (e *execEnv) overConnect(t *testing.T, ctx context.Context) { //nolint:revive // t first, as in the other helpers
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var served sync.WaitGroup
	served.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s := e.streamSession(c)
			served.Go(func() {
				_ = kubeproxy.New().Serve(ctx, s)
				_ = c.Close()
				e.over <- struct{}{}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); e.end(nil); served.Wait() })
	e.at = target{"http://" + ln.Addr().String(), rest.Config{Proxy: noProxy}}
}

// streamSession is the session as a stream session on c, whose deadlines it does not
// have.
func (e *execEnv) streamSession(c net.Conn) *gateway.Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	return &gateway.Session{ID: e.session.ID, Kind: gateway.KindStream, User: e.session.User, Resource: e.session.Resource, Secret: e.session.Secret,
		Dial: e.session.Dial, Recording: e.session.Recording, Log: e.session.Log, Child: e.session.Child, Restrictions: e.session.Restrictions,
		Stream: struct{ io.ReadWriteCloser }{c}}
}

// stream runs the exec or attach of query at path with the executor of protocol.
func (g target) stream(t testing.TB, protocol, path string, q url.Values, o remotecommand.StreamOptions) error {
	t.Helper()
	for name, on := range map[string]bool{"stdin": o.Stdin != nil, "stdout": o.Stdout != nil, "stderr": o.Stderr != nil, "tty": o.Tty} {
		if on {
			q.Set(name, "true")
		}
	}
	u, err := url.Parse(g.url + path + "?" + q.Encode())
	require.NoError(t, err)
	x, err := protocols[protocol](&g.cfg, u)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	return x.StreamWithContext(ctx, o)
}

// execLine is a line of the parent's journal about an exec.
type execLine struct {
	Kind, Decision, Command, Method, Path, Query, Error, SHA256 string
	Status                                                      int
	ReqBytes                                                    int64 `json:"req_bytes"`
	RespBytes                                                   int64 `json:"resp_bytes"`
	DurationUS                                                  int64 `json:"duration_us"`
	Impersonated                                                *struct {
		User, UID string
		Groups    []string
	}
}

// lines are the n lines of the journal, once they are written.
func (e *execEnv) lines(t testing.TB, n int) []execLine {
	t.Helper()
	require.Eventually(t, func() bool { return len(e.sink.kept()) >= n }, 10*time.Second, time.Millisecond)
	got := e.sink.kept()
	require.Len(t, got, n)
	out := make([]execLine, n)
	for i, l := range got {
		require.NoError(t, json.Unmarshal([]byte(l), &out[i]))
	}
	return out
}

// eachWay runs test for every protocol over every entrance.
func eachWay(t *testing.T, run func(ctx context.Context, c *kubetest.Command) error, test func(t *testing.T, e *execEnv, protocol string)) {
	t.Helper()
	for name, in := range execEntrances {
		for protocol := range protocols {
			t.Run(name+"/"+protocol, func(t *testing.T) { test(t, newExecEnv(t, in, run), protocol) })
		}
	}
}

func command(args ...string) url.Values { return url.Values{"command": args, "container": {"app"}} }

// eachRaw runs test for a raw client of each protocol over a connection it can stop
// reading, with deadlines and without.
func eachRaw(t *testing.T, run func(ctx context.Context, c *kubetest.Command) error, test func(t *testing.T, e *execEnv, connect func() *rawClient)) {
	t.Helper()
	for name, in := range map[string]entrance{"front": (*execEnv).overHTTP, "stream": (*execEnv).overConnect} {
		for protocol, connect := range rawClients {
			t.Run(name+"/"+protocol, func(t *testing.T) {
				e := newExecEnv(t, in, run)
				test(t, e, func() *rawClient { return connect(t, e.half()) })
			})
		}
	}
}

// half is the address of e for a raw client.
func (e *execEnv) half() *half {
	return &half{addr: strings.TrimPrefix(e.at.url, "http://"), ended: e.over}
}

// upstream keeps the connections to the API server, for a test to break them.
type upstream struct {
	dial  func(ctx context.Context, network, address string) (net.Conn, error)
	mu    sync.Mutex
	conns []net.Conn
	err   error // of every connection from now on
}

func (u *upstream) connect(ctx context.Context, network, address string) (net.Conn, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.err != nil {
		return nil, u.err
	}
	c, err := u.dial(ctx, network, address)
	if err == nil {
		u.conns = append(u.conns, c)
	}
	return c, err
}

func (u *upstream) fail(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.err = err
}

func (u *upstream) cut() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.conns {
		_ = c.Close()
	}
}
