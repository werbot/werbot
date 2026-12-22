package mcpserver

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// httpSession is the opener of the warm http_request streams, which the pools
// of db_query keep. No resource type has the name: db_query never opens one.
const httpSession = "http_request"

func init() { dbquery.Register(httpSession, openHTTP) }

const (
	// maxAnswer bounds what is read of one answer, heads and chunk framing included.
	maxAnswer = 1 << 20
	// writeGrace is how long a request may still be on its way after its whole
	// answer came; one that takes longer was answered unread.
	writeGrace = 50 * time.Millisecond
)

var (
	// errStale refuses a request on a warm stream that ended, or spoke, while no
	// call used it: the gateway got nothing of the request.
	errStale = errors.New("the warm stream ended")
	// errSpent comes with an answer after which the stream takes no request.
	errSpent = errors.New("the stream is spent")
	errEarly = errors.New("the gateway spoke before the request")
)

// sentError is the failure of a request that may have reached the application.
type sentError struct{ error }

func (e sentError) Unwrap() error { return e.error }

// httpAnswer is an answer with at most MaxOutput bytes of its body.
type httpAnswer struct {
	status int
	header http.Header
	body   []byte
	cut    bool // the body is longer or did not come whole
	last   bool // the stream carries no other answer
}

// httpConn is a gateway stream that carries one request and its answer at a
// time.
type httpConn struct {
	conn net.Conn
	in   io.LimitedReader
	r    *bufio.Reader
	next chan error // the outcome of await
	used bool       // it carried a request
}

func openHTTP(_ context.Context, conn net.Conn) (dbquery.Conn, error) {
	c := &httpConn{conn: conn, in: io.LimitedReader{R: conn}}
	c.r = bufio.NewReader(&c.in)
	c.await()
	return c, nil
}

// await watches the stream until the first byte of the next answer or its
// end, which closes it, also while no call uses it.
func (c *httpConn) await() {
	c.in.N, c.next = maxAnswer, make(chan error, 1)
	go func() {
		_, err := c.r.Peek(1)
		if err != nil {
			_ = c.conn.Close()
		}
		c.next <- err
	}()
}

func (c *httpConn) Close() error { return c.conn.Close() }

// Query sends the request q.Text and returns its httpAnswer as the only value
// of the rows, with errSpent when the stream may not be used again. Nothing
// sends a request twice: only after errStale may the caller send it anew.
func (c *httpConn) Query(ctx context.Context, q dbquery.Query) (dbquery.Result, error) {
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() }) // the end of the call ends its reads and writes
	defer stop()
	if err := c.start(q.Text[:1]); err != nil {
		return dbquery.Result{}, err
	}
	// The gateway may answer before it read the body: a failed write is no result.
	wrote := make(chan error, 1)
	go func() { _, err := io.WriteString(c.conn, q.Text[1:]); wrote <- err }()
	method, _, _ := strings.Cut(q.Text, " ")
	a, err := c.answer(method)
	if err != nil {
		return dbquery.Result{}, sentError{err}
	}
	res := dbquery.Result{Status: dbquery.StatusOK, Rows: [][]any{{a}}}
	if a.last || !wroteAll(wrote) || !stop() { // a call that ended may still be closing the stream
		return res, errSpent
	}
	c.used = true
	c.await()
	return res, nil
}

// start writes the first byte of a request to a stream that is open and
// silent. When it fails, the gateway got nothing of the request.
func (c *httpConn) start(first string) error {
	var err error
	select {
	case err = <-c.next:
		err = cmp.Or(err, errEarly)
	default:
		if _, err = io.WriteString(c.conn, first); err != nil {
			err = cmp.Or(<-c.next, err) // the reason of the end
		}
	}
	if err != nil && c.used {
		return errStale
	}
	return err
}

// answer reads the answer to a request of method past its informational ones.
func (c *httpConn) answer(method string) (httpAnswer, error) {
	if err := <-c.next; err != nil {
		return httpAnswer{}, err
	}
	for {
		resp, err := http.ReadResponse(c.r, &http.Request{Method: method}) //nolint:bodyclose // Close would read a long body to its end; the stream closes instead
		switch {
		case err != nil:
			return httpAnswer{}, err
		case resp.StatusCode == http.StatusSwitchingProtocols:
			return httpAnswer{status: resp.StatusCode, last: true}, nil
		case resp.StatusCode >= http.StatusOK:
			body, err := io.ReadAll(io.LimitReader(resp.Body, MaxOutput+1))
			cut := err != nil || len(body) > MaxOutput
			return httpAnswer{status: resp.StatusCode, header: resp.Header, body: body[:min(len(body), MaxOutput)],
				cut: cut, last: cut || resp.Close}, nil
		}
	}
}

// wroteAll reports whether the whole request was written, within writeGrace.
func wroteAll(wrote <-chan error) bool {
	select {
	case err := <-wrote:
		return err == nil
	case <-time.After(writeGrace):
		return false
	}
}
