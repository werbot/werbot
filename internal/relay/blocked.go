package relay

import (
	"context"
	"time"

	"github.com/coder/websocket"
)

// blockedProbe is the period of the checks of a client whose input waits. The
// first write to a connection that is gone still succeeds and the next one
// fails, so a slot is free within two periods and httpserver.CloseLimit.
const blockedProbe = time.Second

// probeBlocked watches the client while one of its messages waits for the
// gateway: nobody reads conn then, so only a write can tell that the client is
// gone. From blockedProbe on until stop it writes empty messages, which need
// no answer and add nothing to the output, and closes the stream once one
// fails. Unlike a ping they have no time limit: a client that is only slow
// delays the next one.
func probeBlocked(ctx context.Context, conn *websocket.Conn, pipe Pipe) (stop func()) {
	done := make(chan struct{})
	t := time.AfterFunc(blockedProbe, func() {
		for conn.Write(ctx, websocket.MessageBinary, nil) == nil {
			select {
			case <-done:
				return
			case <-time.After(blockedProbe):
			}
		}
		_ = pipe.Close(ReasonClosed)
	})
	return func() {
		t.Stop()
		close(done)
	}
}
