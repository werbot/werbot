package httpproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/werbot/werbot/internal/gateway"
)

// newH2Upstream is a TLS upstream for upstream.example.test that speaks h2
// when enable is set, else HTTP/1.1 only.
func newH2Upstream(t *testing.T, ca *testCA, enable bool) *upstream {
	t.Helper()
	certPEM := ca.issue(t, "upstream.example.test")
	pair, err := tls.X509KeyPair(certPEM, certPEM)
	require.NoError(t, err)
	u := &upstream{}
	u.srv = httptest.NewUnstartedServer(u.handler(nil))
	u.srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	u.srv.EnableHTTP2 = enable
	u.srv.StartTLS()
	t.Cleanup(u.srv.Close)
	return u
}

// newH2CUpstream is a plain-TCP upstream that serves HTTP/1.1 and
// unencrypted HTTP/2 with prior knowledge.
func newH2CUpstream(t *testing.T, h http.Handler) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewUnstartedServer(u.handler(h.ServeHTTP))
	u.srv.Config.Protocols = new(http.Protocols)
	u.srv.Config.Protocols.SetHTTP1(true)
	u.srv.Config.Protocols.SetUnencryptedHTTP2(true)
	u.srv.Start()
	t.Cleanup(u.srv.Close)
	return u
}

func TestHTTP2Upstream(t *testing.T) {
	ca := newCA(t)
	up := mustURL(t, "https://upstream.example.test:443")
	tc, err := UpstreamTLS(up, ca.pem, false, gateway.Secret{})
	require.NoError(t, err)
	for _, c := range []struct {
		name  string
		h2    bool
		major int
	}{{"the upstream speaks only HTTP/1.1", false, 1}, {"the upstream speaks h2", true, 2}} {
		t.Run(c.name, func(t *testing.T) {
			u := newH2Upstream(t, ca, c.h2)
			s, _ := session(u.srv)
			p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: up, TLS: tc})
			require.NoError(t, err)
			defer func() { require.NoError(t, p.Close()) }()
			require.Equal(t, http.StatusOK, do(p, get("/")).Code)
			assert.Equal(t, c.major, u.last(t).ProtoMajor)
		})
	}
}

func TestH2CUpstream(t *testing.T) {
	u := newH2CUpstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s, _ := session(u.srv)
	for scheme, major := range map[string]int{"http": 1, "h2c": 2} {
		p, err := New(s, Config{Guard: freeGuard(t, s), Upstream: mustURL(t, scheme+"://app.example.test:80")})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, do(p, get("/")).Code, scheme)
		assert.Equal(t, major, u.last(t).ProtoMajor, scheme)
		require.NoError(t, p.Close())
	}
}

// echo is the gRPC service of the test: Say answers once, Count streams
// three messages and holds the stream open until release is closed.
type echo struct{ release chan struct{} }

func (e echo) mux() *http.ServeMux {
	mux := http.NewServeMux()
	say := connect.NewUnaryHandler("/test.v1.Echo/Say",
		func(_ context.Context, r *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
			return connect.NewResponse(wrapperspb.String("hello " + r.Msg.Value)), nil
		})
	count := connect.NewServerStreamHandler("/test.v1.Echo/Count",
		func(ctx context.Context, _ *connect.Request[wrapperspb.StringValue], s *connect.ServerStream[wrapperspb.StringValue]) error {
			for _, m := range []string{"1", "2", "3"} {
				if err := s.Send(wrapperspb.String(m)); err != nil {
					return err
				}
			}
			select {
			case <-e.release:
			case <-ctx.Done():
			}
			return nil
		})
	mux.Handle("/test.v1.Echo/Say", say)
	mux.Handle("/test.v1.Echo/Count", count)
	return mux
}

func TestGRPCThroughProxy(t *testing.T) {
	e := echo{release: make(chan struct{})}
	u := newH2CUpstream(t, e.mux())
	p, rec := loggedProxy(t, u, Config{Upstream: mustURL(t, "h2c://app.example.test:80")})
	front := httptest.NewUnstartedServer(p)
	front.EnableHTTP2 = true
	front.StartTLS()
	t.Cleanup(front.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	say := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](front.Client(), front.URL+"/test.v1.Echo/Say", connect.WithGRPC())
	res, err := say.CallUnary(ctx, connect.NewRequest(wrapperspb.String("world")))
	require.NoError(t, err)
	assert.Equal(t, "hello world", res.Msg.Value)
	assert.Equal(t, 2, u.last(t).ProtoMajor)
	assert.Equal(t, "trailers", u.last(t).Header.Get("Te"), "te: trailers reaches the upstream")
	assert.Equal(t, "0", res.Trailer().Get("Grpc-Status"), "the status trailer comes through")

	count := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](front.Client(), front.URL+"/test.v1.Echo/Count", connect.WithGRPC())
	stream, err := count.CallServerStream(ctx, connect.NewRequest(wrapperspb.String("")))
	require.NoError(t, err)
	for _, want := range []string{"1", "2", "3"} { // all before the upstream ends the stream
		require.True(t, stream.Receive(), "message %s: %v", want, stream.Err())
		assert.Equal(t, want, stream.Msg().Value)
	}
	close(e.release)
	assert.False(t, stream.Receive())
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())

	got := lines(t, p, rec)
	require.Len(t, got, 2)
	assert.Equal(t, "/test.v1.Echo/Say", got[0].Path)
	assert.Equal(t, "POST /test.v1.Echo/Say", got[0].Text)
}

// A response is on its way to the client while the upstream still holds
// it open: server-sent events and a chunked stream.
func TestFlushImmediate(t *testing.T) {
	for name, ct := range map[string]string{"event stream": "text/event-stream", "chunked stream": "text/plain"} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", ct)
				_, _ = w.Write([]byte("data: one\n\n"))
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			p := proxyTo(t, u, Config{})
			front := httptest.NewServer(p)
			t.Cleanup(front.Close)

			resp, err := http.Get(front.URL)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			got := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(resp.Body).ReadString('\n')
				got <- line
			}()
			select {
			case line := <-got:
				assert.Equal(t, "data: one\n", line)
			case <-time.After(5 * time.Second):
				t.Fatal("the event did not arrive while the upstream held the response")
			}
			close(release)
		})
	}
}
