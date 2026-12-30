package gateway

import (
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// neverClosed is a connection whose Close waits for a client that is gone.
type neverClosed struct{ free chan struct{} }

func (c neverClosed) Close() error { <-c.free; return nil }

// A connection that does not close holds up neither the next recompute nor the sweeper.
func TestEvictionWaitsForNoClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBudget(1 << 20)
		free := make(chan struct{})
		flood := func() {
			for range 20 {
				cw := &connWindow{conn: neverClosed{free}}
				b.registerConn(cw, uuid.New())
				cw.wireIn.Store(1 << 20)
			}
			require.Greater(t, b.total(), b.limit)
		}
		flood()
		b.triggerEvict()
		synctest.Wait()
		require.LessOrEqual(t, b.total(), b.limit)
		require.False(t, b.recomputing.Load(), "the next recompute may run")
		flood()
		go b.sweep(time.Now())
		synctest.Wait()
		require.LessOrEqual(t, b.total(), b.limit)
		done := make(chan struct{})
		go func() { b.sweep(time.Now()); close(done) }()
		synctest.Wait()
		assert.True(t, closed(done), "the sweeper goes on")
		close(free)
	})
}

// slowInput is a channel with input that arrives in pieces of a size, each after a pause.
type slowInput struct {
	left, size int
	pause      time.Duration
}

func (c *slowInput) Close() error { return nil }
func (c *slowInput) Read(p []byte) (int, error) {
	time.Sleep(c.pause)
	if c.left <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.size)
	c.left -= n
	return n, nil
}

// The input of an evicted channel counts as held until its buffer is empty, and no longer
// than the grace while more arrives.
func TestDrainEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		ch   io.ReadCloser
		want time.Duration
	}{
		"empty":        {&slowInput{pause: time.Hour}, windowDrainIdle},
		"more arrives": {&slowInput{left: windowChannelWindowSize, size: 1000, pause: windowDrainIdle - 10*time.Millisecond}, windowDrainGrace},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var took time.Duration
				gracefulChannelClose(tc.ch, nil, windowDrainGrace, func() { took = time.Since(start) })
				time.Sleep(2 * time.Hour)
				synctest.Wait()
				assert.Equal(t, tc.want, took)
			})
		})
	}
}

// inputChannel is a channel with input.
type inputChannel struct {
	gossh.Channel
	in *slowInput
}

func (c inputChannel) Read(p []byte) (int, error) { return c.in.Read(p) }
func (c inputChannel) Close() error               { return nil }

// What the drain of a shed channel reads leaves the live estimate at once, before a pass.
func TestDrainCountsAsRead(t *testing.T) {
	const input = 1000 * 1000
	b := newTestBudget(1 << 20)
	cw := &connWindow{}
	ch := &windowChannel{Channel: inputChannel{in: &slowInput{left: input, size: 1000}}, cw: cw, budget: b}
	b.register(cw, ch, uuid.New())
	cw.wireIn.Store(input)
	channels, _ := b.recomputeAndEvict(time.Now())
	require.Len(t, channels, 1)
	require.Positive(t, b.draining.Load())
	b.recomputing.Store(true) // holds back the pass after the drain: it starts the count anew
	b.drainVictims(channels, nil)
	require.Eventually(t, func() bool { return b.draining.Load() == 0 && b.payloadReadSince.Load() == input }, 5*time.Second, time.Millisecond)
	assert.Less(t, b.live(), b.limit)
}

// stderrChannel tells the size of the buffer that waits for its extended data.
type stderrChannel struct {
	gossh.Channel
	size chan int
}

func (c stderrChannel) Stderr() io.ReadWriter { return c }
func (c stderrChannel) Read(p []byte) (int, error) {
	c.size <- len(p)
	return 0, io.EOF
}

// Every open channel has a read of its extended data that waits, so its buffer is small.
func TestStderrBufferIsSmall(t *testing.T) {
	size := make(chan int, 1)
	newWindowChannel(stderrChannel{&blockedChannel{}, size}, &connWindow{}, newTestBudget(1<<40), uuid.Nil)
	assert.LessOrEqual(t, <-size, smallRead)
}

// The first gateway of the process starts the sweeper of the budget: it measures without any
// connection that asks for it.
func TestServeStartsWindowSweeper(t *testing.T) {
	newServeEnv(t, time.Second)
	for range 2 { // the start of a connection in another test may be one
		last := sshWindow.lastReco.Load()
		require.Eventually(t, func() bool { return sshWindow.lastReco.Load() != last }, 3*windowTick, 10*time.Millisecond)
	}
}
