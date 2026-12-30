package mongoconnector

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// tap is a database connection that asks f before each write.
type tap struct {
	net.Conn
	f func(b []byte) error
}

func (c tap) Write(b []byte) (int, error) {
	if err := c.f(b); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

// TestUnansweredIntegration: a command that runs when its session ends has
// one line, one that cannot be sent has none. The gateway waits for the reply of
// a client that left; a reply that never comes is told as such.
func TestUnansweredIntegration(t *testing.T) {
	slow := bson.D{{Key: "$where", Value: "sleep(1500) || true"}}
	for name, tc := range map[string]struct {
		send error // of the database connection
		end  func(g *gw, nc net.Conn)
		want string
	}{
		"client leaves": {end: func(_ *gw, nc net.Conn) { _ = nc.Close() }},
		"session ended": {end: func(g *gw, _ net.Conn) { g.stop() }, want: dbproxy.NoReply},
		"not sent":      {send: io.ErrClosedPipe, end: func(*gw, net.Conn) {}},
	} {
		t.Run(name, func(t *testing.T) {
			sent, secret := make(chan struct{}), passwordSecret(standPassword)
			g := listenGW(t, gwOpts{config: standConfig(t), secret: &secret, dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				nc, err := tcpDial(ctx, network, addr)
				return tap{nc, func(b []byte) error {
					if !bytes.Contains(b, []byte("$where")) {
						return nil
					}
					defer close(sent)
					return tc.send
				}}, err
			}})
			nc, db := g.conn(t), randomName(t)
			okReply(t, run(t, nc, 1, bson.D{{Key: "insert", Value: "t"}, {Key: "documents", Value: bson.A{bson.D{{Key: "i", Value: 1}}}}, {Key: "$db", Value: db}}))
			t.Cleanup(func() {
				_ = driver(t, standGW(t, standPassword, gateway.SessionHooks{}).addr, "").Database(db).Drop(context.Background())
			})
			require.NoError(t, mongotest.Send(nc, 2, 0, bson.D{{Key: "find", Value: "t"}, {Key: "filter", Value: slow}, {Key: "$db", Value: db}}))
			select {
			case <-sent:
			case <-time.After(5 * time.Second):
				t.Fatal("the command was not sent")
			}
			time.Sleep(100 * time.Millisecond)
			tc.end(g, nc)
			_ = g.serveErr(t)
			es := g.entries()
			if tc.send != nil {
				require.Len(t, es, 1)
				return
			}
			require.Len(t, es, 2)
			require.Contains(t, es[1].Text, "$where")
			require.Equal(t, []string{"allow", tc.want}, []string{es[1].Decision, es[1].Error})
			require.Positive(t, es[1].DurationUS)
		})
	}
}

// there is the stream of a client that takes what it gets.
type there struct{ io.ReadCloser }

func (there) Write(b []byte) (int, error) { return len(b), nil }

// gone is the stream of a client that left.
type gone struct{ io.ReadCloser }

func (gone) Write([]byte) (int, error) { return 0, io.EOF }

// TestUnansweredOrUnsent: a line tells of a missing reply only when the
// gateway did not get it whole, not when the client did not, on each way a
// reply takes: read ahead, from a side connection, masked.
func TestUnansweredOrUnsent(t *testing.T) {
	body, err := bson.Marshal(bson.D{{Key: "ok", Value: 1.0}, {Key: "text", Value: strings.Repeat("v", 100)}})
	require.NoError(t, err)
	whole := mongodb.AppendMsg(nil, 9, 7, 0, body)
	db, server := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, server) }()
	t.Cleanup(func() { _ = db.Close() })
	mask := gateway.SessionHooks{Mask: func(b []byte) []byte { return b }}
	for name, tc := range map[string]struct {
		ahead bool
		size  int // of the reader: the side connection's gets the reply in parts
		hooks gateway.SessionHooks
		to    io.ReadWriteCloser
	}{"read ahead": {ahead: true, size: bufSize, to: gone{}}, "read ahead, straight to the client": {ahead: true, size: 16, to: there{}},
		"side connection": {size: 16, to: gone{}}, "masked": {size: 16, hooks: mask, to: gone{}}} {
		for n, want := range map[int]string{len(whole): "", len(whole) - 30: dbproxy.NoReply, 0: dbproxy.NoReply} {
			rec := &connectortest.MemRecording{}
			s := &gateway.Session{Recording: rec, Stream: tc.to}
			c := newSession(s, nil, tc.hooks, dbproxy.NewGuard(s, tc.hooks, dbproxy.GuardConfig{Type: "mongodb"}))
			up := &upstream{conn: db, r: bufio.NewReaderSize(bytes.NewReader(whole[:n]), tc.size)}
			if tc.ahead {
				up.readAhead()
			}
			err := c.forward(up, mongodb.Message{RequestID: 7}, dbproxy.Entry{Kind: "command", Text: "insert", Decision: "allow"}, time.Now())
			require.Equal(t, tc.to == gone{} || want != "", err != nil, "it ends the session")
			c.g.Close()
			require.Equal(t, want, rec.Entries()[0].Error, "%s, %d of %d bytes", name, n, len(whole))
		}
	}
}
