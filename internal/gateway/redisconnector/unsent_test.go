package redisconnector

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// gone is the stream of a client that left.
type gone struct{}

func (gone) Write([]byte) (int, error) { return 0, io.EOF }

// TestUnansweredOrUnsentWrite: the line of an approved write tells of a
// missing reply only when the gateway did not get it whole, not when the
// client did not.
func TestUnansweredOrUnsentWrite(t *testing.T) {
	for reply, want := range map[string]string{"+OK\r\n": "", "$5\r\nva": dbproxy.NoReply, "": dbproxy.NoReply, "-ERR no\r\n": "ERR no"} {
		db, server := net.Pipe()
		go func() {
			_, _ = io.WriteString(server, reply)
			_ = server.Close()
		}()
		c := &session{s: &gateway.Session{}, h: gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1000}}, q: newQueue(bufio.NewWriter(gone{}))}
		_, errText, err := c.sideReply(&dbConn{nc: db, r: bufio.NewReader(db)}, gateway.Secret{})
		require.Error(t, err, "it ends the session")
		require.Equal(t, want, errText, "%q", reply)
	}
}

// heldStream holds the write of "+A" until free; its Close returns at once.
type heldStream struct {
	io.ReadWriteCloser
	once       sync.Once
	held, free chan struct{}
}

func (s *heldStream) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("+A")) {
		s.once.Do(func() { close(s.held) })
		<-s.free
		return len(b), nil
	}
	return s.ReadWriteCloser.Write(b)
}

// TestUnansweredAfterTheReplies: when the session ends while a reply is on
// its way to the client, the replies that came have their lines first and
// once; only the rest is told as unanswered.
func TestUnansweredAfterTheReplies(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	client, server := net.Pipe()
	st := &heldStream{ReadWriteCloser: server, held: make(chan struct{}), free: make(chan struct{})}
	got := make(chan struct{})
	go func() { // the database: the login, then a reply for GET a and for GET b
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		var all []byte
		for b := make([]byte, 4096); ; {
			n, err := nc.Read(b)
			if err != nil {
				return
			}
			all = append(all, b[:n]...)
			switch bytes.Count(all, []byte("GET")) {
			case 0:
				_, _ = nc.Write([]byte("+OK\r\n"))
			case 3:
				_, _ = nc.Write([]byte("+A\r\n"))
				<-st.held
				_, _ = nc.Write([]byte("+B\r\n"))
				time.Sleep(50 * time.Millisecond) // until it is read ahead
				close(got)
			}
		}
	}()
	rec := &connectortest.MemRecording{}
	s := &gateway.Session{Resource: gateway.Resource{Name: "cache", Type: "redis", Config: configOf(t, ln.Addr().String(), nil)},
		Stream: st, Recording: rec, Dial: tcpDial, Secret: gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(appPass)}}
	ctx, end := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = Connector{}.Serve(ctx, s) }()
	_, err = client.Write([]byte(enc("GET", "a") + enc("GET", "b") + enc("GET", "c")))
	require.NoError(t, err)
	<-got
	end()
	time.Sleep(50 * time.Millisecond) // until the session waits for the replies only
	close(st.free)
	<-done
	var lines [][2]string
	for _, e := range rec.Entries() {
		lines = append(lines, [2]string{e.Text, e.Error})
	}
	require.Equal(t, [][2]string{{"GET a", ""}, {"GET b", ""}, {"GET c", dbproxy.NoReply}}, lines)
}
