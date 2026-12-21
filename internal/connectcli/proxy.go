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

// Proxy dials ep and copies in to the connection and the connection to out
// until the connection ends (nil) or ctx ends (nil). At the end of in the
// connection's write half is closed (TCP); a WebSocket connection, which has
// none, is closed after proxyDrain unless the gateway ends it first. A relayed
// connection that the gateway closes before the end of in is an error.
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
	var ours, left atomic.Bool // the connection was closed here, not by the gateway; in has ended
	stop := context.AfterFunc(ctx, func() { ours.Store(true); _ = conn.Close() })
	defer stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		_, err := io.Copy(conn, in)
		left.Store(err == nil)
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
	if _, closed := errors.AsType[closedByGateway](err); ours.Load() || closed && left.Load() {
		return nil
	}
	return err
}
