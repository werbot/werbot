package gateway

import (
	"context"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// SignTargetCert of the plain fake: a server without it.
func (*fakeControl) SignTargetCert(context.Context, uuid.UUID, string, []byte) ([]byte, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, nil)
}

// signCall is one SignTargetCert call of signControl.
type signCall struct {
	session uuid.UUID
	login   string
	pub     []byte
}

// signControl is fakeControl answering SignTargetCert with cert; it records the calls.
type signControl struct {
	*fakeControl
	mu    sync.Mutex
	cert  []byte
	calls []signCall
}

func (c *signControl) SignTargetCert(_ context.Context, sessionID uuid.UUID, login string, publicKey []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, signCall{sessionID, login, publicKey})
	return c.cert, nil
}

// caTunnel answers SignTargetCert with cert, or err; it counts and records the calls.
type caTunnel struct {
	writeTunnel
	calls atomic.Int32
	cert  []byte
	got   *gatewayv1.SignTargetCertRequest
}

func (f *caTunnel) SignTargetCert(_ context.Context, r *connect.Request[gatewayv1.SignTargetCertRequest]) (*connect.Response[gatewayv1.SignTargetCertResponse], error) {
	f.calls.Add(1)
	f.got = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&gatewayv1.SignTargetCertResponse{Certificate: f.cert}), nil
}
