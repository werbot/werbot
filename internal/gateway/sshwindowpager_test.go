package gateway

import (
	"bytes"
	"io"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// quietChannel is a channel whose client sends no extended data.
type quietChannel struct{ gossh.Channel }

func (quietChannel) Stderr() io.ReadWriter { return &bytes.Buffer{} }

// connContext is the context of a connection with cw and idle.
type connContext struct {
	ssh.Context
	cw   *connWindow
	idle *connIdle
}

func (c connContext) Value(k any) any {
	switch k {
	case connWindowKey{}:
		return c.cw
	case connIdleKey{}:
		return c.idle
	}
	return nil
}

// A read that waits in the window channel for input is no call the client owes an answer
// for: the end of the session neither closes the channel for it nor leaves it behind.
func TestWaitingReadIsNoCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWatched(t, true)
		wc := newWindowChannel(quietChannel{w.ch}, &connWindow{}, nil, uuid.Nil)
		w.cl.ch = w.cl.channel(wc)
		go func() { _, _ = w.cl.ch.Read(make([]byte, 1)) }()
		synctest.Wait()
		require.True(t, wc.inRead.Load())
		w.end(causeRevoked)
		time.Sleep(10 * watchGrace)
		synctest.Wait()
		assert.Zero(t, w.ch.closes.Load())
		assert.Zero(t, w.cl.conn.left)
		assert.False(t, closed(w.cl.left))
		close(w.cl.ended)
		close(w.ch.free)
	})
}

// pagerChannel is the channel of a session that is over: its client is in a paused pager and
// sent wire bytes on its connection since, none for the channel.
func pagerChannel(b *windowBudget, person uuid.UUID, wire int64) *windowChannel {
	cw := &connWindow{conn: &fakeCloser{}}
	b.registerConn(cw, person)
	ch := &windowChannel{cw: cw, budget: b}
	ch.closed.Store(true)
	b.register(cw, ch, person)
	cw.wireIn.Store(wire)
	return ch
}

// A paused pager whose session is over is not the first victim while a heavier channel
// exists: neither its channel nor its connection.
func TestPausedPagerIsNotFirstVictim(t *testing.T) {
	now := time.Now()
	flood := func(b *windowBudget, person uuid.UUID, wire int64, live bool) {
		cw := &connWindow{conn: &fakeCloser{}}
		ch := &windowChannel{cw: cw, budget: b}
		ch.slotted.Store(true)
		if live {
			ch.lastEmpty.Store(now.UnixNano())
		}
		b.register(cw, ch, person)
		cw.wireIn.Store(wire)
	}
	t.Run("live channels are heavier", func(t *testing.T) {
		b := newTestBudget(30 << 20)
		pager := pagerChannel(b, uuid.New(), 8<<10)
		for range 5 { // 6.7 MiB each, so nobody is hot
			flood(b, uuid.New(), 4300<<10, true)
		}
		victims, conns := b.recomputeAndEvict(now)
		require.NotEmpty(t, victims)
		require.Empty(t, conns)
		require.NotContains(t, victims, pager)
	})
	t.Run("the channels of a hot person are not enough", func(t *testing.T) {
		b := newTestBudget(100 << 20)
		b.recomputing.Store(true) // the passes are those of the test, not the ones that a discard starts
		pager := pagerChannel(b, uuid.New(), 8<<10)
		flood(b, uuid.New(), 17<<20, false) // 27 MiB: hot
		for range 9 {
			flood(b, uuid.New(), 7<<20, false) // 11 MiB: not
		}
		for b.total() > b.limit*windowLowNum/windowLowDen { // more than one pass
			before := b.total()
			victims, conns := b.recomputeAndEvict(now)
			require.NotContains(t, conns, pager.cw, "a connection with a pager closed while heavier channels exist")
			b.drainVictims(victims, conns)
			require.Less(t, b.total(), before)
			b.limit = 80 << 20
		}
	})
}

// Eviction of the channel a pager still reads costs it nothing: the output on its way is
// with the client or in calls that wait for it, only input nobody reads goes.
func TestEvictedPagerKeepsOutput(t *testing.T) {
	b := newTestBudget(1 << 40)
	e := holdSSH(t, b)
	c, transport := e.deafClient(t)
	s, err := c.NewSession()
	require.NoError(t, err)
	out, err := s.StdoutPipe()
	require.NoError(t, err)
	id := e.opened(t, func() { require.NoError(t, s.Start("window")) })
	require.Eventually(t, func() bool { return e.down(id) == windowChannelWindowSize }, 5*time.Second, time.Millisecond)
	transport.deaf.Store(true)
	e.p.active.Terminate(id, "max_duration")
	e.requireFreed(t, id, "max_duration")

	cw := theConn(t, b)
	b.mu.Lock()
	pagers := slices.Collect(maps.Keys(b.conns[cw].channels))
	b.mu.Unlock()
	require.Len(t, pagers, 1)
	pagers[0].evictDrain(windowDrainGrace)
	transport.wake()
	n, err := io.Copy(io.Discard, out)
	require.NoError(t, err)
	assert.EqualValues(t, windowChannelWindowSize, n)
	requireAlive(t, c)
}
