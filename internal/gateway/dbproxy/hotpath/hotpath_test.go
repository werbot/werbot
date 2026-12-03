package hotpath_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

func TestPct(t *testing.T) {
	ds := []time.Duration{5, 1, 4, 2, 3, 10, 9, 8, 7, 6}
	assert.Equal(t, time.Duration(1), hotpath.Pct(ds, 0))
	assert.Equal(t, time.Duration(6), hotpath.Pct(ds, 50))
	assert.Equal(t, time.Duration(10), hotpath.Pct(ds, 99))
	assert.Equal(t, time.Duration(5), ds[0], "the input keeps its order")
}

func TestBestOf(t *testing.T) {
	calls := 0
	hotpath.BestOf(t, func() (bool, string) { calls++; return calls == 2, "r" })
	assert.Equal(t, 2, calls, "stops at the first attempt that passes")

	spy := &recorder{TB: t}
	calls = 0
	hotpath.BestOf(spy, func() (bool, string) { calls++; return false, "slow" })
	assert.Equal(t, hotpath.Attempts, calls)
	assert.True(t, spy.failed, "every attempt over budget fails the test")
}

// recorder is t with Errorf recorded instead of failing.
type recorder struct {
	testing.TB
	failed bool
}

func (r *recorder) Errorf(string, ...any) { r.failed = true }

func TestStand(t *testing.T) {
	t.Setenv("WERBOT_HOTPATH_STAND", "127.0.0.1:1")
	assert.Equal(t, "127.0.0.1:1", hotpath.Stand(t, "WERBOT_HOTPATH_STAND"))
}

// TestRelay sends a request through the reference relay to a server that
// answers each byte with 300 KB (several copy buffers) and
// reads the replies back whole and in order.
func TestRelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		b := make([]byte, 1)
		for {
			if _, err := c.Read(b); err != nil {
				return
			}
			if _, err := c.Write(bytes.Repeat(b, 300_000)); err != nil {
				return
			}
		}
	}()
	c, err := net.Dial("tcp", hotpath.Relay(t, ln.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	for _, b := range []byte("ab") {
		_, err = c.Write([]byte{b})
		require.NoError(t, err)
		got := make([]byte, 300_000)
		_, err = io.ReadFull(c, got)
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat(string(b), 300_000), string(got))
	}
}

func TestStream(t *testing.T) {
	op := func(d time.Duration) func() error { return func() error { time.Sleep(d); return nil } }
	ok, res := hotpath.Stream(t, 1e6, 3, 0.9, op(time.Millisecond), op(20*time.Millisecond), op(10*time.Millisecond))
	assert.True(t, ok, "a gateway faster than the reference passes, however fast direct is: %s", res)
	assert.Contains(t, res, "direct ")
	ok, res = hotpath.Stream(t, 1e6, 3, 0.9, op(5*time.Millisecond), op(5*time.Millisecond), op(50*time.Millisecond))
	assert.False(t, ok, "a tenth of the reference's throughput fails: %s", res)

	spy := &fatal{TB: t}
	func() {
		defer func() { _ = recover() }()
		hotpath.Stream(spy, 1, 1, 0.9, op(0), func() error { return errors.New("x") }, op(0))
	}()
	assert.True(t, spy.failed, "a failed operation fails the test")
}

// fatal is t with Fatalf recorded; it stops the caller as Fatalf does.
type fatal struct {
	testing.TB
	failed bool
}

func (f *fatal) Fatalf(string, ...any) { f.failed = true; panic("fatal") }
