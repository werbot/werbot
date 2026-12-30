package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// TestHTTPSCheckAnswers: what each answer of the server means for a live
// session. ErrNotReady keeps it until the front's CheckTTL is over: the
// server is away or failed itself. ErrAppSessionEnded and ErrDenied end it at
// once, also for a code the server does not use here.
func TestHTTPSCheckAnswers(t *testing.T) {
	e := newHTTPEnv(t)
	a := httpsApps{p: e.p}
	keeps, ended, denied := httpsfront.ErrNotReady, httpsfront.ErrAppSessionEnded, httpsfront.ErrDenied
	other := errors.New("answer")
	for _, tc := range []struct {
		code  connect.Code
		cause error
		want  error
	}{
		{connect.CodeUnavailable, other, keeps},
		{connect.CodeDeadlineExceeded, other, keeps},
		{connect.CodeInternal, other, keeps}, // a failure of its own, as an unreachable database
		{connect.CodeCanceled, other, keeps},
		{connect.CodeNotFound, other, ended},
		{connect.CodePermissionDenied, other, denied},
		{connect.CodeUnauthenticated, other, denied},
		{connect.CodeFailedPrecondition, other, denied},
		{connect.CodeInvalidArgument, other, denied},
		{connect.CodeUnimplemented, other, denied},
		{connect.CodeResourceExhausted, other, denied},
		{connect.CodeAlreadyExists, other, denied},
		{connect.CodeAborted, other, denied},
		{connect.CodeOutOfRange, other, denied},
		{connect.CodeDataLoss, other, denied},
		{connect.CodeUnknown, other, denied},
		{connect.Code(99), other, denied},
		{connect.CodeUnknown, io.ErrUnexpectedEOF, keeps}, // the connection was cut in the answer
		{connect.CodeNotFound, io.ErrUnexpectedEOF, ended},
	} {
		e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
			return AppSession{}, connect.NewError(tc.code, tc.cause)
		}
		assert.Equal(t, tc.want, a.CheckAppSession(t.Context(), [32]byte{}, netip.Addr{}), "%s: %v", tc.code, tc.cause)
	}
	for _, code := range []connect.Code{connect.CodeInternal, connect.CodeCanceled, connect.CodeUnknown} {
		assert.Equal(t, denied, callErr(connect.NewError(code, io.ErrUnexpectedEOF)), "any other call: %s", code)
	}
}

// TestHTTPSCheckAnswerCut: a connection cut between the headers and the body
// of the answer is no refusal.
func TestHTTPSCheckAnswerCut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		w.Header().Set("Content-Length", "100")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // closes the connection
	}))
	t.Cleanup(srv.Close)
	tc := &tunnelClient{callTimeout: 5 * time.Second}
	tc.conn.Store(&tunnelConn{rpc: gatewayv1connect.NewTunnelServiceClient(srv.Client(), srv.URL)})
	e := newHTTPEnv(t)
	e.ctl.check = func(hash [32]byte, ip netip.Addr) (AppSession, error) {
		app, err := tc.CheckAppSession(context.Background(), hash, ip)
		require.Equal(t, connect.CodeUnknown, connect.CodeOf(err), "%v", err)
		return app, err
	}
	assert.Equal(t, httpsfront.ErrNotReady, httpsApps{p: e.p}.CheckAppSession(t.Context(), [32]byte{}, netip.MustParseAddr("192.0.2.7")))
}
