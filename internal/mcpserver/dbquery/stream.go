package dbquery

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"regexp"
	"time"
)

// defaultMaxRows is the agent's row limit of the types whose gateway
// applies none (redis, mongodb, elasticsearch) when a query sets no
// max_rows.
const defaultMaxRows = 1000

// rowLimit is maxRows, or defaultMaxRows for 0.
func rowLimit(maxRows int) int {
	if maxRows == 0 {
		return defaultMaxRows
	}
	return maxRows
}

// retryRefusal is the gateway's text for a query that needs an approval, in
// retry mode: the same text runs again once it is approved.
var retryRefusal = regexp.MustCompile(`^werbot: approval required (\S+): (\S+); rerun after approval$`)

// refused is the Result of a refusal text of the gateway: pending_approval
// for its exact retry text, else denied.
func refused(msg string) Result {
	if r := retryRefusal.FindStringSubmatch(msg); r != nil {
		return Result{Status: StatusPending, ApprovalID: r[1], ApprovalURL: r[2], Message: pendingMessage}
	}
	return Result{Status: StatusDenied, Message: msg}
}

// stream is a gateway stream that carries one request and its reply at a
// time; its session needs no handshake.
type stream struct {
	nc *sentConn
	r  *bufio.Reader
}

func newStream(conn net.Conn) *stream {
	nc := &sentConn{Conn: conn}
	return &stream{nc: nc, r: bufio.NewReader(nc)}
}

// exchange runs fn, which writes one request and reads its reply. A call
// that ends while fn runs cuts the stream; a stream that failed before fn
// wrote a byte ended while idle.
func (s *stream) exchange(ctx context.Context, fn func() (Result, error)) (Result, error) {
	s.nc.sent = false
	stop := context.AfterFunc(ctx, func() { _ = s.nc.SetDeadline(time.Now()) })
	res, err := fn()
	switch {
	case !stop() && err != nil:
		return Result{}, ctx.Err()
	case err != nil && !s.nc.sent:
		return Result{}, fmt.Errorf("%w: %w", errUnsent, err)
	}
	return res, err
}

func (s *stream) Close() error { return s.nc.Close() }

// sentConn notes whether a query wrote any byte to the stream.
type sentConn struct {
	net.Conn
	sent bool
}

func (s *sentConn) Write(b []byte) (int, error) {
	n, err := s.Conn.Write(b)
	s.sent = s.sent || n > 0
	return n, err
}
