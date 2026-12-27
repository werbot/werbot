package gateway_test

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// resetConn is a connection whose input brings a reset once the target has closed it.
type resetConn struct {
	net.Conn
	refused atomic.Int64 // writes that failed
}

func (c *resetConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.refused.Add(1)
		return n, syscall.EPIPE
	}
	return n, nil
}

// unreadCase is a target that answers what the client sent and closes.
type unreadCase struct {
	session func(s *gateway.Session, host string, port uint32)
	greet   func(t *testing.T, f *front) // up to the request; may be nil
	request string
	answer  func(far net.Conn) // takes the request and answers
	late    string             // input for a target that has closed
}

func unreadCases() map[string]unreadCase {
	redisLate := "*3\r\n$3\r\nSET\r\n$4\r\nlate\r\n$1\r\n1\r\n"
	pgLate, _ := (&pgproto3.Query{String: "select late"}).Encode(nil)
	pgRequest, _ := (&pgproto3.Query{String: "select x"}).Encode(nil)
	return map[string]unreadCase{
		"tcp": {session: tcpSession, late: "x", answer: func(far net.Conn) { _, _ = io.WriteString(far, "answer") }},
		"telnet": {late: "x", answer: func(far net.Conn) { _, _ = io.WriteString(far, "answer") },
			session: func(s *gateway.Session, host string, port uint32) {
				resource(s, "telnet", map[string]any{"host": host, "port": port})
			},
			greet: func(t *testing.T, f *front) { // the offers of the gateway, then its wait for the client's window
				t.Helper()
				_, err := io.ReadFull(f.user, make([]byte, 12))
				require.NoError(t, err)
				time.Sleep(2 * time.Second)
			}},
		"postgres": {session: postgresSession, greet: postgresLogin, request: string(pgRequest), late: string(pgLate),
			answer: servePostgresOnce},
		"redis": {session: redisSession, request: redisGet, late: redisLate, answer: serveRedisOnce},
	}
}

const redisGet = "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n"

func redisSession(s *gateway.Session, host string, port uint32) {
	resource(s, "redis", map[string]any{"host": host, "port": port, "tlsMode": "disable", "username": "app"})
}

func serveRedisOnce(far net.Conn) {
	_, _ = far.Read(make([]byte, 256))
	_, _ = io.WriteString(far, "+OK\r\n")
	_, _ = io.ReadFull(far, make([]byte, len(redisGet)))
	_, _ = io.WriteString(far, "$131072\r\n"+strings.Repeat("a", 128<<10)+"\r\n") // more than the gateway sends in one write
}

// servePostgresOnce answers one query and closes.
func servePostgresOnce(far net.Conn) {
	postgresBackend(pgproto3.NewBackend(far, far), func(string) {
		time.AfterFunc(time.Second, func() { _ = far.Close() }) // after the answer
	})
}

// TestUnreadAnswerEndsWithTheAccess: the target has closed, and its answer waits for a client
// that is there, has sent more and does not read. The session goes on and takes that input,
// which reaches neither the target nor the querylog. Whatever ends the session closes the
// client's stream at once.
func TestUnreadAnswerEndsWithTheAccess(t *testing.T) {
	for typ, c := range unreadCases() {
		for _, cause := range gateway.EndCauses() {
			t.Run(typ+"/"+cause.Name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { unreadEnds(t, typ, c, cause) })
			})
		}
	}
}

func unreadEnds(t *testing.T, typ string, c unreadCase, cause gateway.EndCause) {
	var conn *resetConn
	g := gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
		near, far := net.Pipe()
		go func() { c.answer(far); _ = far.Close() }()
		conn = &resetConn{Conn: near}
		return conn, nil
	})
	if cause.Before != nil {
		cause.Before(t, g)
	}
	f, rec := newFront(t), &connectortest.MemRecording{}
	done := g.Run(t.Context(), t, realConnectors[typ], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		c.session(s, "10.0.0.5", 5432)
		s.Recording = rec
	})
	if c.greet != nil {
		c.greet(t, f)
	}
	if c.request != "" {
		send(t, f, []byte(c.request))
	}
	time.Sleep(2 * time.Second) // the target has closed
	synctest.Wait()
	send(t, f, []byte(c.late))
	time.Sleep(10 * time.Second) // longer than input has after a client left
	synctest.Wait()
	require.EqualValues(t, 1, conn.refused.Load(), "the input met a target that has closed")
	require.Empty(t, done, "positive control: the session goes on")
	send(t, f, []byte(c.late))
	send(t, f, []byte(c.late))

	if cause.Now != nil {
		cause.Now(t, g)
	}
	time.Sleep(cause.After)
	synctest.Wait()
	require.Len(t, done, 1, "the session goes on after its end")
	assert.Equal(t, []string{cause.Reason}, g.Ended())
	got, _ := io.ReadAll(f.user)
	assert.Empty(t, got, "output after the end")
	assert.EqualValues(t, 1, conn.refused.Load(), "input for the target after it was gone")
	for _, e := range rec.Entries() {
		assert.NotContains(t, e.Text, "late")
	}
}

// unreading is a client that has ended its input after first, is there and reads nothing.
type unreading struct {
	first  io.Reader
	closed chan struct{}
	once   sync.Once
}

func (c *unreading) Read(p []byte) (int, error) { return c.first.Read(p) }
func (c *unreading) Write([]byte) (int, error)  { <-c.closed; return 0, net.ErrClosed }
func (c *unreading) Close() error               { c.once.Do(func() { close(c.closed) }); return nil }

// TestRedisUnreadAnswerEndsWithTheAccess: a redis client that has ended its input, is there
// and reads nothing holds the session until its idle timeout or any other end.
func TestRedisUnreadAnswerEndsWithTheAccess(t *testing.T) {
	for _, cause := range gateway.EndCauses() {
		t.Run(cause.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
					near, far := net.Pipe()
					go func() { serveRedisOnce(far); _, _ = io.Copy(io.Discard, far) }()
					return near, nil
				})
				if cause.Before != nil {
					cause.Before(t, g)
				}
				done := g.Run(t.Context(), t, realConnectors["redis"], func(s *gateway.Session) {
					s.Kind, s.Stream = gateway.KindStream, &unreading{first: strings.NewReader(redisGet), closed: make(chan struct{})}
					redisSession(s, "10.0.0.5", 6379)
				})
				time.Sleep(50 * time.Second) // under the limits of the causes
				synctest.Wait()
				require.Empty(t, done, "positive control: the session goes on")

				if cause.Now != nil {
					cause.Now(t, g)
				}
				time.Sleep(cause.After)
				synctest.Wait()
				require.Len(t, done, 1, "the session goes on after its end")
				assert.Equal(t, []string{cause.Reason}, g.Ended())
			})
		})
	}
}
