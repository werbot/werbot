package gateway

import (
	"bytes"
	"context"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/tlsca"
)

// attempt is what the fake does with Connect attempt n: reject fails it before any
// snapshot; otherwise it sends snap and ends with closeWith (nil: stays open).
type attempt struct {
	reject, closeWith error
	snap              *gatewayv1.Snapshot
	pool              []string        // sent as pool_instances after the snapshot when set
	hold              <-chan struct{} // delays the snapshot until closed
	closeAfter        time.Duration   // delays closeWith after the snapshot
}

// fakeTunnel is a TunnelService behind real mTLS HTTP/2 that records the calls.
type fakeTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	ca   *tlsca.CA
	cn   string
	plan func(n int) attempt
	push chan *gatewayv1.ConnectResponse // sent on the open stream
	kill chan error                      // ends the open stream with the error
	fp   string                          // a key fingerprint AuthenticateUser accepts besides "SHA256:known"

	mu         sync.Mutex
	starts     []time.Time         // Connect attempts
	closes     []time.Time         // stream ends caused by the plan
	peers      []*x509.Certificate // client certificates of Connect attempts
	hbs        []*gatewayv1.Heartbeat
	pins       []*gatewayv1.PinHostKeyRequest
	pinErr     error
	renewErr   error // returned by RenewCertificate when set
	ends       []*gatewayv1.EndSessionRequest
	rec        recCalls // the spool RPCs, tunnel_fake_rec_test.go
	csrs       [][]byte
	startCalls int
	unaryIP    []string
}

func (f *fakeTunnel) Connect(ctx context.Context, st *connect.BidiStream[gatewayv1.ConnectRequest, gatewayv1.ConnectResponse]) error {
	f.mu.Lock()
	n := len(f.starts)
	f.starts = append(f.starts, time.Now())
	f.mu.Unlock()
	a := f.plan(n)
	if a.reject != nil {
		f.closed()
		return a.reject
	}
	go func() {
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.hbs = append(f.hbs, m.GetHeartbeat())
			f.mu.Unlock()
		}
	}()
	send := func(s *gatewayv1.Snapshot) error {
		return st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_Snapshot{Snapshot: s}})
	}
	if a.hold != nil {
		select {
		case <-a.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := send(a.snap); err != nil {
		return err
	}
	if a.pool != nil {
		if err := st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_PoolInstances{PoolInstances: &gatewayv1.PoolInstances{Ids: a.pool}}}); err != nil {
			return err
		}
	}
	if a.closeWith != nil {
		time.Sleep(a.closeAfter) // short: no need to watch ctx
		f.closed()
		return a.closeWith
	}
	for {
		select {
		case m := <-f.push:
			if err := st.Send(m); err != nil {
				return err
			}
		case err := <-f.kill:
			f.closed()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (f *fakeTunnel) closed() {
	f.mu.Lock()
	f.closes = append(f.closes, time.Now())
	f.mu.Unlock()
}

func (f *fakeTunnel) AuthenticateUser(_ context.Context, r *connect.Request[gatewayv1.AuthenticateUserRequest]) (*connect.Response[gatewayv1.AuthenticateUserResponse], error) {
	f.mu.Lock()
	f.unaryIP = append(f.unaryIP, r.Msg.GetClientIp())
	known := f.fp
	f.mu.Unlock()
	if fp := r.Msg.GetFingerprintSha256(); fp != "SHA256:known" && (known == "" || fp != known) {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	return connect.NewResponse(&gatewayv1.AuthenticateUserResponse{UserId: testUserID.String(), Login: "alice",
		TeamIds: []string{testTeamID.String()}, Country: "NL"}), nil
}

func (f *fakeTunnel) StartSession(ctx context.Context, r *connect.Request[gatewayv1.StartSessionRequest]) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	f.mu.Lock()
	f.startCalls++
	f.mu.Unlock()
	if r.Msg.GetUserId() == uuid.Nil.String() { // hangs
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if r.Msg.GetResourceId() == uuid.Nil.String() { // no credential
		return connect.NewResponse(&gatewayv1.StartSessionResponse{SessionId: testSessionID.String()}), nil
	}
	return connect.NewResponse(&gatewayv1.StartSessionResponse{SessionId: testSessionID.String(),
		Credential: &gatewayv1.Credential{Kind: "password", Value: []byte("pw")}}), nil
}

func (f *fakeTunnel) PinHostKey(_ context.Context, r *connect.Request[gatewayv1.PinHostKeyRequest]) (*connect.Response[gatewayv1.PinHostKeyResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pins = append(f.pins, r.Msg)
	if f.pinErr != nil {
		return nil, f.pinErr
	}
	return connect.NewResponse(&gatewayv1.PinHostKeyResponse{}), nil
}

func (f *fakeTunnel) RenewCertificate(_ context.Context, r *connect.Request[gatewayv1.RenewCertificateRequest]) (*connect.Response[gatewayv1.RenewCertificateResponse], error) {
	f.mu.Lock()
	f.csrs = append(f.csrs, r.Msg.GetCsrDer())
	renewErr := f.renewErr
	f.mu.Unlock()
	if renewErr != nil {
		return nil, renewErr
	}
	cert, err := f.ca.IssueClient(r.Msg.GetCsrDer(), f.cn, time.Hour)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&gatewayv1.RenewCertificateResponse{CertPem: cert}), nil
}

var (
	testUserID    = uuid.MustParse("0198a000-0000-7000-8000-0000000000a1")
	testTeamID    = uuid.MustParse("0198a000-0000-7000-8000-0000000000a2")
	testSessionID = uuid.MustParse("0198a000-0000-7000-8000-0000000000a3")
)

// testSnap is a valid empty snapshot with version v.
func testSnap(v string) *gatewayv1.Snapshot { return &gatewayv1.Snapshot{Version: v} }

// syncBuffer is a log sink safe for concurrent use.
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

// tunnelEnv is a fake tunnel server and an enrolled client with fast test timings.
// The limit of a call stays that of the gateway: load can use up a short one.
type tunnelEnv struct {
	f   *fakeTunnel
	c   *tunnelClient
	reg *metrics.Registry
	log *syncBuffer
	dir string
}

// newTunnelEnv serves f over mTLS and builds a client whose certificate lives for certTTL.
func newTunnelEnv(t *testing.T, plan func(n int) attempt, certTTL time.Duration) *tunnelEnv {
	t.Helper()
	ca := newCA(t)
	f, tunnelURL := serveFakeTunnel(t, ca, plan)

	dir := t.TempDir()
	keyPEM, csr, err := newCSR()
	require.NoError(t, err)
	certPEM, err := ca.IssueClient(csr, f.cn, certTTL)
	require.NoError(t, err)
	cs := &certStore{dir: dir}
	require.NoError(t, cs.Replace(certPEM, keyPEM))
	roots, _, err := singleCA(ca.RootPEM())
	require.NoError(t, err)

	e := &tunnelEnv{f: f, reg: metrics.NewRegistry(), log: &syncBuffer{}, dir: dir}
	e.c = newTunnelClient(state{TunnelURL: tunnelURL}, roots, cs, e.reg, slog.New(slog.NewTextHandler(e.log, nil)))
	e.c.heartbeatEvery, e.c.backoffMin = 50*time.Millisecond, 10*time.Millisecond
	return e
}

// serveFakeTunnel serves a fake TunnelService over mTLS from ca until the test ends; nil plan sends snapshot v1.
func serveFakeTunnel(t *testing.T, ca *tlsca.CA, plan func(n int) attempt) (*fakeTunnel, string) {
	t.Helper()
	f := &fakeTunnel{ca: ca, cn: tlsca.GatewayCN(uuid.New(), uuid.New()), plan: plan,
		push: make(chan *gatewayv1.ConnectResponse), kill: make(chan error)}
	if f.plan == nil {
		f.plan = func(int) attempt { return attempt{snap: testSnap("v1")} }
	}
	cfg, err := ca.ServerTLS([]string{"127.0.0.1"})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.Handle(gatewayv1connect.NewTunnelServiceHandler(f))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var protos http.Protocols
	protos.SetHTTP2(true)
	srv := &http.Server{TLSConfig: cfg, Protocols: &protos, ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/Connect") {
				f.mu.Lock()
				f.peers = append(f.peers, r.TLS.PeerCertificates[0])
				f.mu.Unlock()
			}
			mux.ServeHTTP(w, r)
		})}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	return f, "https://" + ln.Addr().String()
}

// run starts Run until the test ends and checks that it returns nil.
func (e *tunnelEnv) run(t *testing.T, heartbeat func() *gatewayv1.Heartbeat) {
	t.Helper()
	if heartbeat == nil {
		heartbeat = func() *gatewayv1.Heartbeat { return &gatewayv1.Heartbeat{Version: "test"} }
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.c.Run(ctx, heartbeat, func(*gatewayv1.Heartbeat) {}) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
}

func (e *tunnelEnv) metrics(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// with runs fn under the fake's lock.
func (f *fakeTunnel) with(fn func(*fakeTunnel)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// attempts is the number of Connect attempts so far.
func (f *fakeTunnel) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts)
}
