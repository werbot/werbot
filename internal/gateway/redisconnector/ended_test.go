package redisconnector

import (
	"context"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// endedRun serves client in fake time on the connection that target makes, and
// returns the end of the session and its querylog as "<decision> <text>".
func endedRun(t *testing.T, client *connectortest.SlowClient, target func() net.Conn) (log []string, err error) {
	t.Helper()
	rec := &connectortest.MemRecording{}
	err = Connector{}.Serve(t.Context(), &gateway.Session{ID: uuid.New(), Kind: gateway.KindStream, Stream: client, Recording: rec,
		Resource: gateway.Resource{ID: uuid.New(), Name: "cache", Type: "redis", Config: configOf(t, "10.0.0.5:6379", nil)},
		Secret:   gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(appPass)},
		Dial:     func(context.Context, string, string) (net.Conn, error) { return target(), nil }})
	for _, e := range rec.Entries() {
		log = append(log, e.Decision+" "+e.Text)
	}
	return log, err
}

// takes lets the login in and reads the commands.
func takes(c net.Conn, commands ...string) {
	login := make([]byte, 256)
	_, _ = c.Read(login)
	_, _ = io.WriteString(c, "+OK\r\n")
	_, _ = io.ReadFull(c, make([]byte, len(strings.Join(commands, ""))))
}

// A client that is there gets the whole reply of a database that has closed, however
// long it takes, also when it still sends. A command that the database did not take is
// an error of the session and no line of the querylog.
func TestRedisTargetEnds(t *testing.T) {
	get, sub := enc("GET", "k"), enc("SUBSCRIBE", "news")
	reply := bulk(string(connectortest.LongAnswer()))
	for name, c := range map[string]struct {
		first, answer string
		log           []string
	}{
		"replies in order":     {get, reply, []string{"allow GET k"}},
		"a last error":         {get, reply + "-ERR closing\r\n", []string{"allow GET k"}},
		"frames after a watch": {sub, "*3\r\n$9\r\nsubscribe\r\n$4\r\nnews\r\n:1\r\n" + reply, []string{"allow SUBSCRIBE news"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := connectortest.NewSlowClient()
				client.First, client.Each = c.first, enc("SET", "late", "1")
				log, err := endedRun(t, client, func() net.Conn {
					return connectortest.NewEndedTarget(func(nc net.Conn) { takes(nc, c.first) }, []byte(c.answer))
				})
				require.ErrorIs(t, err, syscall.EPIPE)
				require.True(t, client.Got.String() == c.answer, "%d bytes of %d", client.Got.Len(), len(c.answer))
				require.Equal(t, c.log, log)
			})
		})
	}
}

// A client that has ended its input gets every reply due, however long it takes to read.
func TestRedisInputEndsSlowClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		get, reply := enc("GET", "k"), bulk(string(connectortest.LongAnswer()))
		client := connectortest.NewSlowClient()
		client.First, client.Each = get, ""
		log, err := endedRun(t, client, func() net.Conn {
			near, far := net.Pipe()
			go func() { takes(far, get); _, _ = io.WriteString(far, reply); _, _ = io.Copy(io.Discard, far) }()
			return near
		})
		require.NoError(t, err)
		require.True(t, client.Got.String() == reply, "%d bytes of %d", client.Got.Len(), len(reply))
		require.Equal(t, []string{"allow GET k"}, log)
	})
}

// The same while a SELECT waits behind a long reply.
func TestRedisInputEndsBehindABarrier(t *testing.T) {
	old := drainTimeout
	drainTimeout = 500 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	const size = 32 << 20 // more than the buffers on the way
	g := startGW(t, startFake(t).addr, gwOpts{})
	c := g.client(t)
	c.send(t, enc("BIG", strconv.Itoa(size))+enc("SELECT", "1"))
	_, err := io.ReadFull(c.nc, make([]byte, 1)) // the reply is on its way
	require.NoError(t, err)
	require.NoError(t, c.nc.(*net.TCPConn).CloseWrite())
	time.Sleep(4 * drainTimeout) // the client is busy elsewhere
	got, err := io.Copy(io.Discard, c.nc)
	require.NoError(t, err)
	require.EqualValues(t, len("33554432\r\n")+size+len("\r\n+OK\r\n"), got)
	require.NoError(t, g.ended(t))
}

// After the input has ended, drainTimeout counts from the last byte of the database or the
// last write to the client: a reply in parts arrives whole while each of them comes in
// time, small ones too, and a longer wait ends the session.
func TestRedisInputEndsReplyInParts(t *testing.T) {
	const parts = 6
	for name, size := range map[string]int{"small parts": 100, "large parts": 512 << 10} { // a large one takes the client 2 s
		for gap, whole := range map[time.Duration]bool{drainTimeout - time.Second: true, drainTimeout + time.Millisecond: false} {
			t.Run(name+", "+gap.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client := connectortest.NewSlowClient()
					get := enc("GET", "k")
					client.First, client.Each = get, ""
					want := bulk(strings.Repeat("x", parts*size))
					start := time.Now()
					_, err := endedRun(t, client, func() net.Conn {
						near, far := net.Pipe()
						go func() {
							takes(far, get)
							for part := range slices.Chunk([]byte(want), size) {
								next := time.Now().Add(gap + time.Duration(size)*time.Second/(256<<10)) // after the client took the part
								if _, err := far.Write(part); err != nil {
									return
								}
								time.Sleep(time.Until(next))
							}
						}()
						return near
					})
					took := time.Since(start)
					time.Sleep(time.Minute) // the database sees the end
					require.NoError(t, err)
					if whole {
						require.True(t, client.Got.String() == want, "%d bytes of %d", client.Got.Len(), len(want))
						return
					}
					require.Less(t, client.Got.Len(), 2*size)
					require.Less(t, took, drainTimeout+3*time.Second)
				})
			})
		}
	}
}
