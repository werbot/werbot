package pgconnector

import (
	"bufio"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// roomSide is a client side of its own, and an item three of which do not fit.
func roomSide(ctx context.Context) (*clientSide, func() *item) {
	name := strings.Repeat("n", maxKept*2/5)
	return &clientSide{ctx: ctx, in: gateway.NewInput(io.Discard), w: bufio.NewWriter(io.Discard), out: &clientWriter{}, q: newQueue()},
		func() *item { return &item{kind: 'B', entry: dbproxy.Entry{Statement: name}} }
}

// waits runs room for it, which must end within a second with want.
func waits(t *testing.T, c *clientSide, it *item, want error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.room(it) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, want)
	case <-time.After(time.Second):
		t.Fatal("it still waits")
	}
}

// A place that is freed between the look at the queue and the wait is not
// missed, nor are several at once; one that was freed long ago wakes a waiter
// for nothing, and it waits on.
func TestRoomMissesNoFreedPlace(t *testing.T) {
	c, item := roomSide(t.Context())
	require.NoError(t, c.push(item(), 0))
	require.NoError(t, c.push(item(), 0))
	it := item()
	require.ErrorIs(t, c.q.full(it), errKept)
	c.q.pop()
	c.q.pop() // two places, one value: nobody waited yet
	select {
	case <-c.q.freed:
	default:
		t.Fatal("a waiter that had just looked would not wake up")
	}
	require.NoError(t, c.q.full(it), "both places are free")
	require.NoError(t, c.push(item(), 0))
	require.NoError(t, c.push(item(), 0))

	c.q.freed <- struct{}{} // an old one
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c.ctx = ctx
	waits(t, c, item(), context.DeadlineExceeded)
}

// A queue that is full at each step never leaves the client side waiting:
// a lost wake-up would end it with the limit, for no reply comes later.
func TestRoomUnderPressure(t *testing.T) {
	shortRoomTick(t, 500*time.Millisecond)
	const n = 5000
	c, item := roomSide(t.Context())
	go func() {
		for got := 0; got < n; {
			if c.q.peek() != nil {
				c.q.pop()
				got++
			}
		}
	}()
	for range n {
		require.NoError(t, c.push(item(), 0), "a wake-up was lost")
	}
}

func TestRoomEndsWithTheSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c, item := roomSide(ctx)
	gone := make(chan struct{})
	c.gone = gone
	require.NoError(t, c.push(item(), 0))
	require.NoError(t, c.push(item(), 0))
	time.AfterFunc(50*time.Millisecond, func() { close(gone) })
	waits(t, c, item(), io.EOF)
	c.gone = nil
	time.AfterFunc(50*time.Millisecond, cancel)
	waits(t, c, item(), context.Canceled)
}

// The time without progress starts again with each place that is freed, also
// when it is not enough for the item that waits.
func TestRoomCountsFromTheLastReply(t *testing.T) {
	shortRoomTick(t, 40*time.Millisecond)
	const small = 3 * busyTicks / 2
	c, _ := roomSide(t.Context())
	for range small {
		require.NoError(t, c.push(&item{kind: 'B', entry: dbproxy.Entry{Statement: strings.Repeat("n", maxKept/small)}}, 0))
	}
	go func() {
		for range small {
			time.Sleep(3 * roomTick / 2)
			c.q.pop()
		}
	}()
	require.NoError(t, c.push(&item{kind: 'B', entry: dbproxy.Entry{Statement: strings.Repeat("n", maxKept)}}, 0))
}

// Few ticks are enough while the database skips to a Sync or a reply waits for
// the client, else many.
func TestStuck(t *testing.T) {
	c, _ := roomSide(t.Context())
	require.False(t, c.stuck(busyTicks-1), "the database is busy")
	require.True(t, c.stuck(busyTicks), "too long also for that")
	c.q.skip.Store(true)
	require.True(t, c.stuck(stuckTicks))
	require.False(t, c.stuck(stuckTicks-1), "the reply may be on its way")
	c.q.skip.Store(false)

	r, w := io.Pipe()
	s := countedStream{w, &c.out.writes}
	done := make(chan error, 1)
	go func() {
		_, err := s.Write(make([]byte, 2*ioBuf+1))
		done <- err
	}()
	for i := range uint64(3) { // each piece the client takes counts
		require.Eventually(t, func() bool { return c.out.writes.Load() == 2*i+1 }, 5*time.Second, time.Millisecond)
		require.True(t, c.stuck(stuckTicks), "a piece waits")
		_, err := io.ReadFull(r, make([]byte, min(ioBuf, 2*ioBuf+1-int(i)*ioBuf)))
		require.NoError(t, err)
	}
	require.NoError(t, <-done)
	require.EqualValues(t, 6, c.out.writes.Load())
	require.False(t, c.stuck(stuckTicks), "nothing waits")

	require.NoError(t, r.Close())
	n, err := s.Write(make([]byte, 2*ioBuf))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Zero(t, n)
}

// What an item keeps of a name is what its line has of it.
func TestItemKeepsTheNameCut(t *testing.T) {
	c, _ := roomSide(t.Context())
	require.Len(t, c.newItem('P', dbproxy.Op{Statement: strings.Repeat("n", 1<<20)}).entry.Statement, dbproxy.MaxLogText+len(dbproxy.Truncated))
}
