package connectcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// LeaveDrain is how long input still goes to the target after the local program
// has left. A target that reads none of it does not hold the session longer.
const LeaveDrain = 5 * time.Second

// serveTCP accepts local connections until the listener closes and forwards
// each one over its own direct-tcpip channel: one gateway session per
// connection. It returns after every forward ended.
func (b *binding) serveTCP(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	var wait time.Duration
	for {
		conn, err := b.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // EMFILE and the like: try again, as net/http does
			wait = min(max(2*wait, 5*time.Millisecond), time.Second)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		wait = 0
		wg.Go(func() { b.forward(ctx, conn) })
	}
}

// forward relays conn and a direct-tcpip channel both ways, once conn passed
// the token check of an HTTP port (admitted). An end of input
// on one side is passed on as a half-close. Once the gateway's side ended, the
// forward ends when conn's side ended too or the gateway closed the channel;
// a dropped link or the end of ctx ends it at once. Output that conn does not
// take means that the local program has left, and the forward ends after
// LeaveDrain. While the target sends nothing, a program that left looks like
// one that has finished its input.
func (b *binding) forward(ctx context.Context, conn net.Conn) {
	defer conn.Close()                                          //nolint:errcheck // closed either way
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })() // also ends a pending token check
	if !admitted(conn) {
		return
	}
	ch, reqs, err := b.openChannel(ctx, "direct-tcpip", conn.RemoteAddr())
	if err != nil {
		if ctx.Err() == nil {
			_, _ = fmt.Fprintln(b.stderr, b.openText(err))
		}
		return
	}
	defer context.AfterFunc(ctx, func() { _ = ch.Close() })()
	var wg sync.WaitGroup
	defer wg.Wait()
	closed := make(chan struct{})
	wg.Go(func() { ssh.DiscardRequests(reqs); close(closed) }) // reqs ends when the channel closes
	wg.Go(func() { _, _ = io.Copy(b.stderr, ch.Stderr()) })
	up := make(chan struct{})
	go func() {
		defer close(up)
		_, _ = io.Copy(ch, conn)
		_ = ch.CloseWrite()
	}()
	var left <-chan time.Time
	if _, err := io.Copy(conn, ch); err != nil { // the channel's data ends before its close
		left = time.After(LeaveDrain)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	select {
	case <-up:
	case <-closed:
	case <-left:
	}
	_ = conn.Close()
	_ = ch.Close() // ends a write that waits
	<-up
}
