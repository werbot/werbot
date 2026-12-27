package tunnel

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// hangingForget is Sessions on a database that does not answer ForgetLost.
type hangingForget struct{ Sessions }

func (hangingForget) ForgetLost(ctx context.Context, _, _ uuid.UUID, _ []uuid.UUID) error {
	<-ctx.Done()
	return ctx.Err()
}

// The list of a refused gateway decides within the heartbeat timeout or not at
// all: later it says nothing about the sessions that started meanwhile.
func TestRefusedListInTime(t *testing.T) {
	b := newBenchTLS(t, func(h *Hub) { h.hbTimeout = 200 * time.Millisecond }, nil, func(d *Deps) {
		d.Gateways, d.Sessions = &versionFake{Gateways: d.Gateways}, hangingForget{d.Sessions}
	})
	c := b.instance(t, b.org, uuid.New()).connect(t, &gatewayv1.Heartbeat{Version: "1.2.0"})
	wantCode(t, c.closed(t, 5*time.Second), connect.CodeFailedPrecondition, "")
}
