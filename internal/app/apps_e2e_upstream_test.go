package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// appUpstream is the web application behind a site: /ws echoes WebSocket
// messages (its Accept compares Origin with the Host it sees), any other
// path answers 200 "ok". It keeps the headers of the last plain request,
// the Host under "Host".
type appUpstream struct {
	*httptest.Server
	mu   sync.Mutex
	last http.Header
	hits int
}

func startAppUpstream(t *testing.T) *appUpstream {
	t.Helper()
	u := &appUpstream{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow() //nolint:errcheck // echo
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil || c.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		h.Set("Host", r.Host)
		u.mu.Lock()
		u.last, u.hits = h, u.hits+1
		u.mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	})
	u.Server = httptest.NewServer(mux)
	t.Cleanup(u.Close)
	return u
}

// seen is the headers of the last plain request and the number of them.
func (u *appUpstream) seen() (http.Header, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last, u.hits
}

// startGRPCUpstream is an h2c gRPC service: Say answers "hello <name>",
// Count streams one, two, three.
func startGRPCUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/test.v1.Echo/Say", connect.NewUnaryHandler("/test.v1.Echo/Say",
		func(_ context.Context, r *connect.Request[wrapperspb.StringValue]) (*connect.Response[wrapperspb.StringValue], error) {
			return connect.NewResponse(wrapperspb.String("hello " + r.Msg.GetValue())), nil
		}))
	mux.Handle("/test.v1.Echo/Count", connect.NewServerStreamHandler("/test.v1.Echo/Count",
		func(_ context.Context, _ *connect.Request[wrapperspb.StringValue], s *connect.ServerStream[wrapperspb.StringValue]) error {
			for _, m := range []string{"one", "two", "three"} {
				if err := s.Send(wrapperspb.String(m)); err != nil {
					return err
				}
			}
			return nil
		}))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// verifyAssertion verifies jwt with the server's /oauth/keys and returns
// its claims.
func verifyAssertion(t *testing.T, base, jwt string) map[string]any {
	t.Helper()
	res, err := http.Get(base + "/oauth/keys") //nolint:noctx // loopback test server
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	var set jose.JSONWebKeySet
	require.NoError(t, json.NewDecoder(res.Body).Decode(&set))
	jws, err := jose.ParseSigned(jwt, []jose.SignatureAlgorithm{jose.ES256})
	require.NoError(t, err)
	keys := set.Key(jws.Signatures[0].Header.KeyID)
	require.Len(t, keys, 1)
	payload, err := jws.Verify(keys[0])
	require.NoError(t, err, "the JWKS of the server verifies the assertion")
	var claims map[string]any
	require.NoError(t, json.Unmarshal(payload, &claims))
	return claims
}

// wsEcho dials wss://host/ws through b with origin and sends one message;
// it returns the handshake status and the echo.
func wsEcho(t *testing.T, b *http.Client, host, origin string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // a missing echo fails fast
	defer cancel()
	c, res, err := websocket.Dial(ctx, "wss://"+host+"/ws", &websocket.DialOptions{HTTPClient: b, //nolint:bodyclose // websocket.Dial owns the body
		HTTPHeader: http.Header{"Origin": {origin}}})
	if err != nil {
		require.NotNil(t, res, "%v", err)
		return res.StatusCode, ""
	}
	defer c.CloseNow() //nolint:errcheck // test client
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("ping")))
	_, got, err := c.Read(ctx)
	require.NoError(t, err)
	return res.StatusCode, string(got)
}
