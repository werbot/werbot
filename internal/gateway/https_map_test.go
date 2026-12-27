package gateway

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// bearerConn is an http connector whose clients send the app session token
// as a bearer token.
type bearerConn struct{ webConn }

func (bearerConn) Type() string                { return "bearerapp" }
func (bearerConn) AcceptsBearerAppToken() bool { return true }

func init() {
	connector.Register(connector.Type{Name: "bearerapp", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"bearerapp.connect"},
		Kinds: []connector.Kind{connector.KindHTTP}, Recorded: []connector.Kind{connector.KindHTTP}, RecordFormat: connector.RecordQuerylog})
	RegisterConnector(bearerConn{webConn{h: theWebHandler}})
}

// TestHTTPSOpenErrorMapping: the pipeline's open errors reach the front as
// its refusals; no live app session is ErrAppSessionEnded, only from a
// CheckAppSession answer; a tunnel call that cannot reach the server is not
// a refusal.
func TestHTTPSOpenErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err, want error
	}{
		{ErrDenied, httpsfront.ErrDenied},
		{ErrRestricted, httpsfront.ErrDenied},
		{ErrFilterUnsupported, httpsfront.ErrDenied},
		{controlErr(connect.NewError(connect.CodePermissionDenied, nil)), httpsfront.ErrDenied},
		{ErrNotReady, httpsfront.ErrNotReady},
		{controlErr(connect.NewError(connect.CodeUnavailable, nil)), httpsfront.ErrNotReady},
		{ErrHeld, errFrontHeld},
		{appCheckErr(unavailable(HeldText)), errFrontHeld},
		{ErrBusy, httpsfront.ErrBusy},
		{ErrSpoolMax, httpsfront.ErrBusy},
		{appCheckErr(connect.NewError(connect.CodeNotFound, nil)), httpsfront.ErrAppSessionEnded},
		{appCheckErr(connect.NewError(connect.CodePermissionDenied, nil)), httpsfront.ErrDenied},
		{appCheckErr(connect.NewError(connect.CodeUnavailable, nil)), httpsfront.ErrNotReady},
	} {
		assert.Equal(t, tc.want, openErr(tc.err), tc.err.Error())
	}
	for _, tc := range []struct {
		err, want error
	}{
		{nil, nil},
		{connect.NewError(connect.CodeUnavailable, nil), httpsfront.ErrNotReady},
		{connect.NewError(connect.CodeDeadlineExceeded, nil), httpsfront.ErrNotReady},
		{unavailable("another text"), httpsfront.ErrNotReady},
		{unavailable(HeldText), errFrontHeld},
		{appCheckErr(unavailable(HeldText)), errFrontHeld},
		{connect.NewError(connect.CodeNotFound, nil), httpsfront.ErrDenied},
		{appCheckErr(connect.NewError(connect.CodeNotFound, nil)), httpsfront.ErrAppSessionEnded},
		{connect.NewError(connect.CodePermissionDenied, nil), httpsfront.ErrDenied},
		{errAppAnswer, httpsfront.ErrDenied},
	} {
		assert.Equal(t, tc.want, callErr(tc.err), fmt.Sprint(tc.err))
	}
	assert.ErrorIs(t, appEndCause(httpsfront.ErrLogout), ErrLogout)
	assert.ErrorIs(t, appEndCause(httpsfront.ErrAppSessionEnded), ErrAppSessionEnded)
	assert.NoError(t, appEndCause(httpsfront.ErrNotReady))
}

// TestHTTPSRedeem: a login code goes to the server with its state; an
// access token (Werbot-Token) goes as one and is its own app session token.
func TestHTTPSRedeem(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	tun := &appsTunnel{redeem: &gatewayv1.RedeemAppCodeResponse{SessionId: uuid.NewString(), Token: "app-token-new", ExpiresAt: timestamppb.New(exp)}} //nolint:gosec // test token
	a := httpsApps{tc: newAgentTunnel(t, tun)}
	res, ip := uuid.New(), netip.MustParseAddr("192.0.2.7")
	token, got, err := a.RedeemAppCode(t.Context(), httpsfront.Redeem{Code: "c1", State: "s1", ResourceID: res, ClientIP: ip})
	require.NoError(t, err)
	assert.Equal(t, "app-token-new", token)
	assert.True(t, exp.Equal(got))
	token, _, err = a.RedeemAppCode(t.Context(), httpsfront.Redeem{AccessToken: "wat_cli", ResourceID: res, ClientIP: ip})
	require.NoError(t, err)
	assert.Equal(t, "wat_cli", token, "an access token is its own app session token")
	tun.mu.Lock()
	require.Len(t, tun.redeems, 2)
	assert.Equal(t, "c1", tun.redeems[0].GetCode())
	assert.Equal(t, "s1", tun.redeems[0].GetState())
	assert.Equal(t, "wat_cli", tun.redeems[1].GetAccessToken())
	assert.Equal(t, res.String(), tun.redeems[1].GetResourceId())
	tun.redeem = nil
	tun.mu.Unlock()
	_, _, err = a.RedeemAppCode(t.Context(), httpsfront.Redeem{Code: "c2", State: "s1", ResourceID: res, ClientIP: ip})
	assert.ErrorIs(t, err, httpsfront.ErrDenied, "a code the server refuses")
}

// TestHTTPSRoute: a label routes to the snapshot's http resource; Bearer
// is set only for a connector that takes a bearer app token; without a
// snapshot the gateway is not ready.
func TestHTTPSRoute(t *testing.T) {
	e := newHTTPEnv(t)
	e.m["rapi"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rweb", "web", "webapp"}, res{"rapi", "api", "bearerapp"}))
	a := httpsApps{p: e.p}
	rt, err := a.route("web")
	require.NoError(t, err)
	assert.Equal(t, httpsfront.Route{ResourceID: e.webID, Name: "web"}, rt)
	rt, err = a.route("api")
	require.NoError(t, err)
	assert.Equal(t, httpsfront.Route{ResourceID: e.m["rapi"], Name: "api", Bearer: true}, rt)
	_, err = a.route("nowhere")
	assert.ErrorIs(t, err, httpsfront.ErrUnknownApp)
	e.f.setPolicy(nil)
	_, err = a.route("web")
	assert.ErrorIs(t, err, httpsfront.ErrNotReady, "no snapshot: not ready, never an unknown application")
}
