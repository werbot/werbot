package gateway

import (
	"cmp"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// modelChannel is the receive buffer of x/crypto: packets that are read in order, together no
// more than a window.
type modelChannel struct {
	gossh.Channel
	packets []int64 // what is left of each
	held    int64   // of all of them
}

func (c *modelChannel) Read(p []byte) (int, error) {
	n := int64(0)
	for n < int64(len(p)) && len(c.packets) > 0 {
		k := min(int64(len(p))-n, c.packets[0])
		n, c.held = n+k, c.held-k
		if c.packets[0] -= k; c.packets[0] == 0 {
			c.packets = c.packets[1:]
		}
	}
	return int(n), nil
}

func (c *modelChannel) Close() error { return nil }

// receive takes a packet of n bytes with frame bytes around it, when it fits into the window.
func (c *modelChannel) receive(cw *connWindow, n, frame int64) bool {
	if c.held+n > windowChannelWindowSize {
		return false
	}
	c.packets, c.held = append(c.packets, n), c.held+n
	cw.wireIn.Add(n + frame)
	return true
}

// waits is the least that the budget must charge for what waits in c.
func (c *modelChannel) waits() int64 {
	if c.held == 0 {
		return 0
	}
	framing := int64(len(c.packets)-1) * windowMinFrame // the first may be read in part
	return min((c.held+framing)*windowKNum/windowKDen, windowCapPerChannel)
}

// modelConn is a connection in a budget, with channels that the test fills and reads.
type modelConn struct {
	b    *windowBudget
	cw   *connWindow
	open map[*windowChannel]*modelChannel
	shed map[*windowChannel]*modelChannel
}

func newModelConn(channels int) *modelConn {
	c := &modelConn{b: newTestBudget(1 << 40), cw: &connWindow{}, open: map[*windowChannel]*modelChannel{}, shed: map[*windowChannel]*modelChannel{}}
	for range channels {
		c.add()
	}
	return c
}

func (c *modelConn) add() (*windowChannel, *modelChannel) {
	m := &modelChannel{}
	c.cw.chans.Add(1)
	ch := newWindowChannel(nil, c.cw, c.b, uuid.Nil)
	ch.Channel, ch.uncount = m, func() { c.cw.chans.Add(-1) }
	ch.slotted.Store(true)
	c.open[ch] = m
	return ch, m
}

// tick is what the sweeper does, without a pass that sheds.
func (c *modelConn) tick() {
	c.b.sweep(time.Now())
}

// evict sheds ch; the discard reads it later.
func (c *modelConn) evict(ch *windowChannel) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	c.b.removeLocked(ch)
	c.b.shed[ch] = struct{}{}
	c.shed[ch] = c.open[ch]
	delete(c.open, ch)
}

// check fails when a channel or the connection is charged with less than what waits.
func (c *modelConn) check(t *testing.T, msg ...any) {
	t.Helper()
	var all int64
	for ch, m := range c.open {
		all += m.waits()
		require.GreaterOrEqual(t, ch.occupancy(), m.waits(), msg...)
	}
	for _, m := range c.shed {
		all += m.waits()
	}
	c.b.recomputeAndEvict(time.Now())
	require.GreaterOrEqual(t, c.b.pinned.Load(), all, msg...)
}

// Whatever a client does with its channels, in packets of any size and mixed, while they are read
// in bursts, stand still, open, end and are shed in the middle: no channel and no connection is
// charged with less than what waits there.
func TestWindowChargeIsNeverTooLow(t *testing.T) {
	const steps = 4000
	buf := make([]byte, 3*windowMaxPacketPayload)
	sizes := []int64{1, 1, 1000, windowMaxPacketPayload - 1, windowMaxPacketPayload}
	for seed := range uint64(40) {
		r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test
		c := newModelConn(3)
		pick := func(from map[*windowChannel]*modelChannel) (*windowChannel, *modelChannel) {
			chans := slices.SortedFunc(maps.Keys(from), func(a, b *windowChannel) int { return cmp.Compare(a.seq, b.seq) })
			if len(chans) == 0 {
				return nil, nil
			}
			ch := chans[r.IntN(len(chans))]
			return ch, from[ch]
		}
		read := func(ch *windowChannel, m *modelChannel, most int) {
			for range most {
				if m.held > 0 {
					_, _ = ch.Read(buf[:1+r.IntN(len(buf))])
				}
			}
		}
		for step := range steps {
			ch, m := pick(c.open)
			switch n := r.IntN(100); {
			case ch == nil || n < 2 && len(c.open) < 8:
				c.add()
			case n < 45:
				size, frame := sizes[r.IntN(len(sizes))], windowMinFrame+r.Int64N(2)*30
				for range r.IntN(300) {
					m.receive(c.cw, size, frame)
				}
			case n < 85:
				read(ch, m, r.IntN(100))
			case n < 86: // its session is over, and x/crypto ended it
				ch.over(true)
				delete(c.open, ch)
			case n < 88:
				c.evict(ch)
			case n < 94:
				if ch, m := pick(c.shed); ch != nil {
					read(ch, m, r.IntN(200))
					if m.held == 0 {
						c.b.releaseDrain(ch)
						ch.over(true)
						delete(c.shed, ch)
					}
				}
			default:
				c.tick()
			}
			c.check(t, "seed %d, step %d", seed, step)
		}
	}
}

// The same with the buffers of x/crypto and a real client. Between the bursts the test waits until
// all that was sent has come, so what waits is what was sent and not read.
func TestWindowChargeIsNeverTooLowOverSSH(t *testing.T) {
	const channels = 3
	r := rand.New(rand.NewPCG(1, 1)) //nolint:gosec // a test
	p := newEmptyPair(t, channels, 0)
	sizes := []int64{1, 1000, windowMaxPacketPayload}
	var models [channels]modelChannel
	var count connWindow // only for receive
	buf := make([]byte, 2*windowMaxPacketPayload)
	require.NoError(t, p.chans[2].CloseWrite()) // half closed: nobody can prove that it is empty
	for step := range 300 {
		for i := range channels {
			size := sizes[r.IntN(len(sizes))]
			for range r.IntN(100) {
				// the client hears of the last reads only later
				if models[i].held+size <= windowChannelWindowSize-5*windowMaxPacketPayload && models[i].receive(&count, size, 0) {
					_, err := p.client[i].Write(make([]byte, size))
					require.NoError(t, err)
				}
			}
		}
		_, _, err := p.conn.SendRequest("all has come", true, nil) // the answer comes after all of it
		require.NoError(t, err)
		if step%10 < 7 { // else all stands still
			for i := range channels {
				for range r.IntN(60) {
					if models[i].held > 0 {
						n, err := p.chans[i].Read(buf[:1+r.IntN(len(buf))])
						require.NoError(t, err)
						_, _ = models[i].Read(buf[:n])
					}
				}
			}
		}
		p.b.sweep(time.Now())
		var all int64
		for i := range models {
			all += models[i].waits()
			require.GreaterOrEqual(t, p.chans[i].occupancy(), models[i].waits(), "step %d, channel %d", step, i)
		}
		require.GreaterOrEqual(t, p.b.total(), all, "step %d", step)
	}
}

// An upload whose target is slower than the client is never seen empty. Its framing does not
// add up in the charge, however long it runs.
func TestWindowLongUploadDoesNotAddUp(t *testing.T) {
	const upload, step = 8 << 30, 64 << 20
	buf := make([]byte, windowMaxPacketPayload)
	c := newModelConn(0)
	ch, m := c.add()
	for read := 0; read < upload; {
		for m.receive(c.cw, 1000, 60) {
		}
		n, _ := ch.Read(buf)
		if read += n; read%step < n {
			c.b.recomputeAndEvict(time.Now()) // no tick of the sweeper: a Read may wait at each of them
			require.Less(t, c.b.pinned.Load(), int64(20<<20))
		}
	}
}

// The baseline moves after a window of reads, so the window here must be the one of x/crypto: a
// client can send so much and no more before anything is read.
func TestWindowIsTheOneOfTheLibrary(t *testing.T) {
	p := newEmptyPair(t, 1, 0)
	before := p.cw.wireIn.Load()
	p.upload(p.client[0], 2*windowChannelWindowSize, windowMaxPacketPayload)
	var last int64
	require.Eventually(t, func() bool {
		n := p.cw.wireIn.Load() - before
		same := n > 0 && n == last
		last = n
		return same
	}, 10*time.Second, 300*time.Millisecond)
	assert.GreaterOrEqual(t, last, int64(windowChannelWindowSize))
	assert.Less(t, last, int64(windowChannelWindowSize+windowMaxPacketPayload))
}
