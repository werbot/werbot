package relay

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// pingBrowser pings the browser every r.ping until ctx ends. One that does not
// answer within pongTimeout is gone: its connection drops and the stream ends.
// While its input is blocked nobody reads its answer either: it hears that the
// program does not take the input.
func (r *Relay) pingBrowser(ctx context.Context, conn *websocket.Conn, pipe Pipe, blocked *atomic.Bool) {
	t := time.NewTicker(r.ping)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, min(r.ping, pongTimeout))
		err := conn.Ping(pctx)
		cancel()
		switch {
		case err == nil || ctx.Err() != nil:
			continue
		case blocked.Load():
			_ = pipe.Close(ReasonInputBlocked) // toBrowser tells the client
		default:
			_ = conn.CloseNow() // first: nobody is there for the handshake of a Close
			_ = pipe.Close(ReasonClosed)
		}
		return
	}
}
