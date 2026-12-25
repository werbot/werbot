package gateway

import (
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// keepalive sends keepalive@openssh.com on the connection of ctx every d until
// stop is called or the channel ends: a connection that waits for an approval
// carries no data, and NATs or load balancers may drop it.
func keepalive(ctx ssh.Context, d time.Duration) (stop func()) {
	conn, _ := ctx.Value(ssh.ContextKeyConn).(gossh.Conn)
	if conn == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if _, _, err := conn.SendRequest("keepalive@openssh.com", true, nil); err != nil {
					return
				}
			}
		}
	}()
	return func() { close(done) }
}
