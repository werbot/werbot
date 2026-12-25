//go:build unix

package app

import (
	"bufio"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// newSink is a TCP target that keeps its input lines and, after the line "go", sends
// without end.
func newSink(t *testing.T) (addr string, got func() string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var in syncBuffer
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close() //nolint:errcheck // a test connection
				for sc := bufio.NewScanner(c); sc.Scan(); {
					_, _ = in.Write(append(sc.Bytes(), '\n'))
					if sc.Text() == "go" {
						go func() { _, _ = io.Copy(c, connectortest.Endless{}) }()
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), in.String
}

// slowRate is the way back to a slow client, in bytes a second.
const slowRate = 64 << 10

// pausedConn is the connection of a client that stops to read while paused, and reads at
// slowRate while slow.
type pausedConn struct {
	net.Conn
	mu   sync.RWMutex
	slow atomic.Bool
	data atomic.Int64 // when it read data of a target last, in Unix ns
}

// dataSize is less than a read of data of a target, and more than one of an answer.
const dataSize = 4 << 10

func (c *pausedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.RLock() // waits while paused
	defer c.mu.RUnlock()
	if c.slow.Load() {
		time.Sleep(time.Duration(n) * time.Second / slowRate)
	}
	if n >= dataSize {
		c.data.Store(time.Now().UnixNano())
	}
	return n, err
}

// openChannel is a running channel of a client: where its input goes and the output
// that nobody reads yet.
type openChannel struct {
	in  io.Writer
	out io.Reader
}

// stalled waits until the target sent much and, unless it moves, nothing more gets
// through to the client.
func stalled(t *testing.T, p *connectortest.Tap, moves bool, name string) {
	t.Helper()
	var last int64
	since := time.Now()
	require.Eventually(t, func() bool {
		down := p.State().Down
		if down != last {
			last, since = down, time.Now()
		}
		return down > 1<<20 && (moves || time.Since(since) > 300*time.Millisecond)
	}, 25*time.Second, 20*time.Millisecond, name) // the race detector makes it slow
}
