package relay

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetOnClose is the gateway end of a bridged stream as the gateway's
// tunnel client sees it: reading the bridge's close frame it closes the
// response, which resets the HTTP/2 stream and so cancels the Stream
// handler's ctx, the ctx Bridge runs with.
type resetOnClose struct {
	Pipe
	reset  context.CancelFunc
	closed atomic.Bool
}

func (p *resetOnClose) Close(reason string) error {
	p.closed.Store(true)
	err := p.Pipe.Close(reason)
	p.reset()
	return err
}

// TestRemoteBridgeHoldsGatewayStream: a gateway that answers at once and
// closes (an exec the policy denies: its stderr text, then "denied") keeps
// its stream until the browser replica's side ended, so the browser reads
// the whole answer and its close reason. Closing the gateway end first lets
// the gateway reset the call, which cut the bridge to the browser replica:
// the tail was lost, or the ticket never arrived (ErrAwaitTimeout).
func TestRemoteBridgeHoldsGatewayStream(t *testing.T) {
	c := newCluster(t, 2, func(_ int, r *Relay) { r.awaitTimeout = wait / 2 }) // a lost ticket fails as on CI
	b, bridge := c.rs[0], c.rs[1]
	g := startGateway(t, c, nil)
	type opened struct {
		p   Pipe
		err error
	}
	browser := make(chan opened, 1)
	go func() {
		p, err := b.Exec(context.Background(), agent, "srv", "rm -rf /", nil)
		browser <- opened{p, err}
	}()
	id := take(t, g.ids)

	gw, gateway := memPair()
	require.NoError(t, gateway.Write([]byte("Command denied: rm -rf /\n")))
	require.NoError(t, gateway.Close(ReasonDenied))
	ctx, reset := context.WithCancel(WithCaller(context.Background(), c.tk.org, c.tk.inst))
	defer reset()
	held := &resetOnClose{Pipe: gw, reset: reset}
	results := make(chan error, 1)
	go func() {
		results <- bridge.Bridge(ctx, id, held)
		gw.end()
	}()

	o := take(t, browser)
	require.NoError(t, o.err)
	assert.Never(t, held.closed.Load, 300*time.Millisecond, 10*time.Millisecond, "the gateway end stays open while the browser has not read")
	assert.Equal(t, "Command denied: rm -rf /\n", readData(t, o.p))
	assert.Equal(t, ReasonDenied, readClose(t, o.p))
	require.NoError(t, take(t, results))
	assert.True(t, held.closed.Load(), "the gateway end closes once the browser's side ended")
	drained(t, b, bridge)
}
