package sftpproxy

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// readFrame is a READ request with id id.
func readFrame(id int) []byte {
	return frame(cat([]byte{typeRead}, u32(uint32(id)), str("h"), u64(0), u32(16))) //nolint:gosec // test ids
}

// lateConn is the gateway's end of a client connection. While held is not nil,
// a write returns only once it is closed, though the client has all its bytes.
// A read deadline is the client's end of input; writes go on.
type lateConn struct {
	net.Conn
	held chan struct{}
}

func (c *lateConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.held != nil {
		<-c.held
	}
	return n, err
}

func (c *lateConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = io.EOF
	}
	return n, err
}

// TestProxyFullPipeline: a client that keeps MaxInFlight requests open sends the
// next one as soon as it has read an answer, also while the gateway's write of
// that answer has not returned yet.
func TestProxyFullPipeline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ids []uint32 // READs, by the target's id
		target, _ := startFake(t, 3, func(p packet, r request) []packet {
			if p.typ != typeRead {
				return fakeFS(p, r)
			}
			ids = append(ids, p.id)
			var due []uint32
			switch len(ids) {
			case MaxInFlight:
				due = ids[:1]
			case MaxInFlight + 1:
				due = ids[1:]
			}
			var out []packet
			for _, id := range due {
				out = append(out, statusPacket(id, fxEOF, "End of file"))
			}
			return out
		})
		cli, srv := net.Pipe()
		conn := &lateConn{Conn: srv}
		s := runOn(t, &fakeGuard{}, cli, conn, target, "/home/u")
		s.open(t)
		synctest.Wait()
		conn.held = make(chan struct{})
		for i := range MaxInFlight {
			_, err := cli.Write(readFrame(i))
			require.NoError(t, err)
		}
		_, _, err := readPacket(cli, nil)
		require.NoError(t, err)
		_, err = cli.Write(readFrame(MaxInFlight))
		require.NoError(t, err)
		synctest.Wait() // the gateway has judged it, the write of the answer is still held
		close(conn.held)
		for i := range MaxInFlight {
			if _, _, err := readPacket(cli, nil); err != nil {
				t.Fatalf("answer %d: %v; Proxy: %v", i+2, err, s.wait(t))
			}
		}
		require.NoError(t, s.end(t))
	})
}

// TestProxyInFlightLimit: 65 requests, as many as an OpenSSH upload keeps open,
// may await their answers, one more ends the session. For a client that does not
// read, the answer being written is no longer one of them.
func TestProxyInFlightLimit(t *testing.T) {
	silent := func(p packet, r request) []packet {
		if p.typ == typeRead {
			return nil
		}
		return fakeFS(p, r)
	}
	for name, tc := range map[string]struct {
		target func(packet, request) []packet
		most   int
	}{
		"target does not answer": {silent, 65},
		"client does not read":   {fakeFS, 66},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target, _ := startFake(t, 3, tc.target)
				s := run(t, &fakeGuard{}, target, "/home/u")
				s.open(t)
				for i := range tc.most {
					_, err := s.cli.Write(readFrame(i))
					require.NoError(t, err)
					synctest.Wait()
				}
				require.Empty(t, s.done, "Proxy ended within the limit")
				_, err := s.cli.Write(readFrame(tc.most))
				require.NoError(t, err)
				require.ErrorIs(t, s.wait(t), ErrTooManyRequests)
			})
		})
	}
}

// TestProxyEndBeforeLastAnswer: a client that ends its input while its last
// answer is due, or being written, still gets all of it.
func TestProxyEndBeforeLastAnswer(t *testing.T) {
	for name, head := range map[string]int{"due": 0, "being written": 4} { // bytes read before the end
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ended := make(chan struct{})
				target, _ := startFake(t, 3, func(p packet, r request) []packet {
					if p.typ == typeRead && head == 0 {
						<-ended
					}
					return fakeFS(p, r)
				})
				cli, srv := net.Pipe()
				s := runOn(t, &fakeGuard{}, cli, &lateConn{Conn: srv}, target, "/home/u")
				s.open(t)
				_, err := cli.Write(readFrame(1))
				require.NoError(t, err)
				got := make([]byte, head)
				_, err = io.ReadFull(cli, got)
				require.NoError(t, err)
				require.NoError(t, srv.SetReadDeadline(time.Now()))
				synctest.Wait()
				close(ended)
				synctest.Wait()
				_, _, err = readPacket(io.MultiReader(bytes.NewReader(got), cli), nil)
				require.NoError(t, err, "the answer was cut")
				require.NoError(t, s.wait(t))
			})
		})
	}
}
