package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// stalledStreams browsers stop reading at once: at 256 KiB each they hold
// more than the 1 MiB Go gives a whole connection by default.
const stalledStreams = 5

// Browsers that stop reading hold only their own streams: another call of the
// same gateway, over the same connection, still answers in time.
func TestStalledStreamsKeepGatewayCalls(t *testing.T) {
	s := startStack(t)
	gw := s.enrollEdge(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	tickets := s.connectEdge(ctx, t, gw)
	authenticate := func() error {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second) // a stall can ease after about 4 s: a longer limit would miss it
		defer cancel()
		_, err := gw.client.AuthenticateUser(cctx, connect.NewRequest(&gatewayv1.AuthenticateUserRequest{
			By: &gatewayv1.AuthenticateUserRequest_Login{Login: "nobody"}, ClientIp: "10.0.0.1"}))
		return err
	}
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(authenticate()), "answered before the stall")

	hc, sent := s.aliceHTTP(t), make(chan struct{})
	for range stalledStreams {
		browser, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.url, "http")+"/api/terminal?resource=far", &websocket.DialOptions{ //nolint:bodyclose // websocket.Dial owns the body
			HTTPClient: hc, HTTPHeader: http.Header{"Origin": {s.url}}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = browser.CloseNow() })
		st := gw.client.Stream(ctx)
		require.NoError(t, st.Send(&gatewayv1.StreamRequest{Frame: &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Open{
			Open: &gatewayv1.StreamOpen{TicketId: nextTicket(t, tickets)}}}}))
		require.NoError(t, st.Send(dataFrame([]byte("ready"))))
		rctx, stop := context.WithTimeout(ctx, wsWait)
		_, got, err := browser.Read(rctx)
		stop()
		require.NoError(t, err)
		require.Equal(t, "ready", string(got), "the stream works while the browser reads")

		go func() { // the browser reads no more: Send blocks once every buffer on the way is full
			chunk := dataFrame(bytes.Repeat([]byte("x"), 32<<10))
			for st.Send(chunk) == nil {
				select {
				case sent <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	for stalled := false; !stalled; {
		select {
		case <-sent:
		case <-time.After(time.Second):
			stalled = true
		}
	}

	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(authenticate()), "answered during the stall")
}

// The tunnel server grants 256 KiB per stream, all a stalled client can make
// it hold, and 64 MiB per connection, enough for every stream it serves at
// once. net/http documents a lower ceiling for
// the connection than it enforces: a Go release that enforces it fails here.
func TestTunnelReceiveWindows(t *testing.T) {
	s := startStack(t)
	gw := s.enrollEdge(t)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(gw.res.GetCaPem())))
	conn, err := tls.Dial("tcp", strings.TrimPrefix(gw.res.GetTunnelUrl(), "https://"), &tls.Config{MinVersion: tls.VersionTLS13,
		RootCAs: roots, NextProtos: []string{"h2"}, Certificates: []tls.Certificate{withCert(t, gw.key, []byte(gw.res.GetCertPem()))}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(wsWait)))

	_, err = conn.Write([]byte(http2.ClientPreface))
	require.NoError(t, err)
	frames := http2.NewFramer(conn, conn)
	require.NoError(t, frames.WriteSettings())
	f, err := frames.ReadFrame()
	require.NoError(t, err)
	settings, ok := f.(*http2.SettingsFrame)
	require.True(t, ok, "%T", f)
	stream, _ := settings.Value(http2.SettingInitialWindowSize)
	assert.EqualValues(t, 256<<10, stream)
	streams, _ := settings.Value(http2.SettingMaxConcurrentStreams)
	assert.LessOrEqual(t, uint64(streams)*uint64(stream), uint64(64<<20), "all streams of a connection may stall")
	size, _ := settings.Value(http2.SettingMaxFrameSize)
	assert.EqualValues(t, 16<<10, size, "the write buffer a gateway keeps per open stream")
	var update *http2.WindowUpdateFrame
	for update == nil { // after the acknowledged settings; the deadline ends the wait
		f, err = frames.ReadFrame()
		require.NoError(t, err)
		update, _ = f.(*http2.WindowUpdateFrame)
	}
	assert.EqualValues(t, 64<<20, update.Increment+65535, "added to the initial window of HTTP/2")
}

// enrollEdge enrolls an instance without a gateway process in a new pool that
// serves the ssh resource "far".
func (s *stack) enrollEdge(t *testing.T) enrolled {
	t.Helper()
	ctx := context.Background()
	pool, err := s.api.gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	id := pool.Msg.GetGateway().GetId()
	tok, err := s.api.gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: id}))
	require.NoError(t, err)
	s.createResource(t, uuid.MustParse(id), "far", "ssh", s.sshConfigOf(t), "", true)
	return enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, s.url), tok.Msg.GetToken())
}

// connectEdge brings gw online for ssh and returns the tickets of the streams
// the server asks it to open.
func (s *stack) connectEdge(ctx context.Context, t *testing.T, gw enrolled) <-chan string {
	t.Helper()
	st := gw.client.Connect(ctx)
	require.NoError(t, st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{
		Heartbeat: &gatewayv1.Heartbeat{Version: "test", Connectors: []string{"ssh"}}}}))
	tickets := make(chan string, stalledStreams)
	go func() {
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			if o := m.GetOpenStream(); o != nil {
				tickets <- o.GetTicketId()
			}
		}
	}()
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM gateway_instance WHERE id = $1 AND 'ssh' = ANY(connectors)", gw.res.GetInstanceId()) == 1
	}, settle, 20*time.Millisecond)
	return tickets
}

func nextTicket(t *testing.T, tickets <-chan string) string {
	t.Helper()
	select {
	case id := <-tickets:
		return id
	case <-time.After(wsWait):
		t.Fatal("the server asked for no stream")
		return ""
	}
}

func dataFrame(b []byte) *gatewayv1.StreamRequest {
	return &gatewayv1.StreamRequest{Frame: &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Data{Data: b}}}
}
