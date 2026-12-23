package connectcli

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"
)

// proxyDrain is how long Proxy waits for the gateway's end after the end of
// its input on a connection without a write half-close; tests shorten it.
var proxyDrain = 5 * time.Second

// proxyLeave is how long after the gateway closed a relayed connection the
// input may end and still count as the first to go: an ssh that logs out tells
// the gateway, which can close before ssh has closed its side here.
const proxyLeave = time.Second

// Proxy dials ep and copies in to the connection and the connection to out
// until the connection ends (nil) or ctx ends (nil). At the end of in the
// connection's write half is closed (TCP); a WebSocket connection, which has
// none, is closed after proxyDrain unless the gateway ends it first. A relayed
// connection that the gateway closes is an error unless in has ended by then or
// ends within proxyLeave.
// ponytail: a read of in pending when Proxy returns ends with in's next data or
// end; in is the process's stdin, which ends with the process.
func Proxy(ctx context.Context, ep Endpoint, in io.Reader, out io.Writer) error {
	conn, err := Dial(ctx, ep)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck // the error is in the copy
	return copyBoth(ctx, conn, in, out)
}

// copyBoth is Proxy over conn.
func copyBoth(ctx context.Context, conn net.Conn, in io.Reader, out io.Writer) error {
	var ours atomic.Bool        // the connection was closed here, not by the gateway
	left := make(chan struct{}) // closed when in has ended
	stop := context.AfterFunc(ctx, func() { ours.Store(true); _ = conn.Close() })
	defer stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		if _, err := io.Copy(conn, in); err == nil {
			close(left)
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
			return
		}
		select {
		case <-time.After(proxyDrain):
			ours.Store(true)
			_ = conn.Close()
		case <-done:
		}
	}()
	_, err := io.Copy(out, conn)
	if ours.Load() {
		return nil
	}
	if _, closed := errors.AsType[closedByGateway](err); closed {
		select {
		case <-left:
			return nil
		case <-ctx.Done():
			return nil
		case <-time.After(proxyLeave):
		}
	}
	return err
}
