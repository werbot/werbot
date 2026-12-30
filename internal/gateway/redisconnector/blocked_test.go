package redisconnector

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/redcon"
)

// fakeList is a Redis fake with one list: BLPOP waits as long as its connection is
// open, RPUSH gives the element to one that waits, else to the list, LLEN counts.
type fakeList struct {
	addr string

	mu      sync.Mutex
	waiting []redcon.Conn
	list    []string
}

func startFakeList(t *testing.T) *fakeList {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := &fakeList{addr: ln.Addr().String()}
	srv := redcon.NewServer("", f.handle, func(redcon.Conn) bool { return true }, func(c redcon.Conn, _ error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.leave(c)
	})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *fakeList) leave(c redcon.Conn) {
	for i, w := range f.waiting {
		if w == c {
			f.waiting = append(f.waiting[:i:i], f.waiting[i+1:]...)
			return
		}
	}
}

func (f *fakeList) waiters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiting)
}

func (f *fakeList) handle(c redcon.Conn, cmd redcon.Command) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.ToUpper(string(cmd.Args[0])) {
	case "BLPOP":
		f.waiting = append(f.waiting, c)
	case "RPUSH":
		v := string(cmd.Args[2])
		if len(f.waiting) == 0 {
			f.list = append(f.list, v)
		} else {
			w := f.waiting[0]
			f.leave(w)
			_, _ = w.NetConn().Write([]byte("*2\r\n" + bulk("q") + bulk(v)))
		}
		c.WriteInt(max(len(f.list), 1))
	case "LLEN":
		c.WriteInt(len(f.list))
	default:
		c.WriteString("OK")
	}
}

// A client that has left while its BLPOP waits ends the session within drainTimeout, and
// the command with it: an element that comes later stays in the list for others. A client
// that is there gets its element, however long it waits.
func TestRedisBlockedCommandClientLeaves(t *testing.T) {
	old := drainTimeout
	drainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	f := startFakeList(t)
	g := startGW(t, f.addr, gwOpts{})
	other, err := net.Dial("tcp", f.addr)
	require.NoError(t, err)
	defer other.Close()
	direct := newClient(other)

	here := g.client(t)
	here.send(t, enc("BLPOP", "q", "0"))
	time.Sleep(3 * drainTimeout)
	require.Equal(t, 1, f.waiters())
	require.Equal(t, ":1\r\n", direct.do(t, "RPUSH", "q", "first"))
	require.Equal(t, "*2\r\n"+bulk("q")+bulk("first"), here.read(t))
	require.NoError(t, here.close(t, g))

	gone := g.client(t)
	gone.send(t, enc("BLPOP", "q", "0"))
	require.Eventually(t, func() bool { return f.waiters() == 1 }, 5*time.Second, time.Millisecond)
	left := time.Now()
	require.NoError(t, gone.close(t, g))
	require.Less(t, time.Since(left), drainTimeout+2*time.Second)
	require.Eventually(t, func() bool { return f.waiters() == 0 }, time.Second, time.Millisecond, "the command still waits")
	require.Equal(t, ":1\r\n", direct.do(t, "RPUSH", "q", "second"))
	require.Equal(t, ":1\r\n", direct.do(t, "LLEN", "q"), "the element is there for others")
}
