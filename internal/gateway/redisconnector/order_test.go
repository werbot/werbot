package redisconnector

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// pipeDial dials a database whose connection has no buffer (net.Pipe): a
// write of the gateway returns once db, which serves the other side after
// the login, has read all of it.
func pipeDial(db func(r *bufio.Reader, w io.Writer)) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		gwSide, dbSide := net.Pipe()
		go func() {
			defer dbSide.Close() //nolint:errcheck // a test's database
			r := bufio.NewReader(dbSide)
			if readCommand(r, func() {}) == nil { // AUTH
				_, _ = io.WriteString(dbSide, "+OK\r\n")
				db(r, dbSide)
			}
		}()
		return gwSide, nil
	}
}

// readCommand reads one command and calls early before the bytes of its last
// argument.
func readCommand(r *bufio.Reader, early func()) error {
	number := func() (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	n, err := number()
	for i := range n {
		size, err := number()
		if err != nil {
			return err
		}
		if i == n-1 {
			early()
		}
		if _, err := r.Discard(size + len("\r\n")); err != nil {
			return err
		}
	}
	return err
}

// TestRedisReplyBeforeTheEndOfTheCommand: a database that answers before it
// has read the whole command gets the rest of it, and each reply goes to its
// command. The database reads on only once the client has the reply, so the
// gateway handles the reply while its write still runs.
func TestRedisReplyBeforeTheEndOfTheCommand(t *testing.T) {
	for _, size := range []int{64 << 10, 1 << 20, 16 << 20} {
		set := enc("SET", "k", strings.Repeat("v", size))
		for name, cmds := range map[string][]string{
			"pipeline": {set, enc("PING"), set, enc("GET", "k")},
			"MULTI":    {enc("MULTI"), set, enc("GET", "k"), set, enc("EXEC")},
		} {
			t.Run(name+"/"+strconv.Itoa(size), func(t *testing.T) {
				seen := make(chan struct{}, len(cmds))
				g := startGW(t, "db.test:6379", gwOpts{dial: pipeDial(func(r *bufio.Reader, w io.Writer) {
					for i := range cmds {
						if readCommand(r, func() {
							_, _ = io.WriteString(w, ":"+strconv.Itoa(i)+"\r\n")
							select {
							case <-seen:
							case <-time.After(30 * time.Second):
							}
						}) != nil {
							return
						}
					}
					_, _ = r.ReadByte() // until the gateway leaves
				})})
				c := g.client(t)
				go func() { _, _ = io.WriteString(c.nc, strings.Join(cmds, "")) }()
				_ = c.nc.SetReadDeadline(time.Now().Add(30 * time.Second))
				for i := range cmds {
					got, err := c.next()
					if err != nil {
						t.Fatalf("reply %d: %v; the session: %v", i, err, g.ended(t))
					}
					require.Equal(t, ":"+strconv.Itoa(i)+"\r\n", got)
					seen <- struct{}{}
				}
				require.NoError(t, c.close(t, g))
				es := g.rec.Entries()
				require.Len(t, es, len(cmds))
				for i, e := range es {
					require.Empty(t, e.Error)
					require.Contains(t, cmds[i], e.Text[:3], "in the order of the commands")
				}
			})
		}
	}
}

// TestRedisFullQueue: a command that waits for a place holds up neither the
// commands before it nor their replies. The database answers nothing before
// it has as many commands as may wait.
func TestRedisFullQueue(t *testing.T) {
	const n = 2*maxPending + 1
	g := startGW(t, "db.test:6379", gwOpts{dial: pipeDial(func(r *bufio.Reader, w io.Writer) {
		for i := range n {
			if readCommand(r, func() {}) != nil {
				return
			}
			if (i+1)%maxPending == 0 {
				for k := range maxPending {
					_, _ = io.WriteString(w, ":"+strconv.Itoa(i+1-maxPending+k)+"\r\n")
				}
			}
		}
		_, _ = io.WriteString(w, ":"+strconv.Itoa(n-1)+"\r\n")
		_, _ = r.ReadByte()
	})})
	c := g.client(t)
	go func() {
		_, _ = io.WriteString(c.nc, strings.Repeat(enc("PING"), n-1)+enc("SET", "k", strings.Repeat("v", 2*bufSize)))
	}()
	for i := range n {
		require.Equal(t, ":"+strconv.Itoa(i)+"\r\n", c.read(t))
	}
	require.NoError(t, c.close(t, g))
}

// TestRedisFullQueueNotSent: when the queue is full and the commands in it
// cannot be sent, no reply will free a place: the next command does not wait.
func TestRedisFullQueueNotSent(t *testing.T) {
	db, server := net.Pipe()
	_ = server.Close()
	in := gateway.NewInput(db)
	c := &session{db: &dbConn{nc: db, in: in, w: bufio.NewWriterSize(in, bufSize)}, q: newQueue(bufio.NewWriter(io.Discard))}
	ping := [][]byte{[]byte("PING")}
	for range maxPending { // less than the write buffer holds
		require.NoError(t, c.send(ping, slot{}))
	}
	done := make(chan error, 1)
	go func() { done <- c.send(ping, slot{}) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(5 * time.Second):
		c.q.close()
		t.Fatal("the session is held up")
	}
}
