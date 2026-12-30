package gateway

import (
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// upload sends n bytes on ch in packets of size and is done when the gateway has read them.
func (p *emptyPair) upload(ch gossh.Channel, n int64, size int) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for block := make([]byte, size); n > 0; n -= int64(size) {
			if _, err := ch.Write(block); err != nil {
				return
			}
		}
	}()
	return done
}

// Terminals that nobody types in cost nothing beside an upload on their connection, and after
// it nothing of the upload is left in the charge.
func TestWindowTerminalsBesideUpload(t *testing.T) {
	const terminals = 10
	p := newEmptyPair(t, 1+terminals, 0)
	for _, ch := range p.chans {
		ch.slotted.Store(true)
		go func() { _, _ = io.Copy(io.Discard, ch) }()
	}
	done := p.upload(p.client[0], 512<<20, windowMaxPacketPayload)
	for !closed(done) {
		p.tick()
		assert.Less(t, p.b.total(), int64(3*windowChannelWindowSize*windowKNum/windowKDen))
	}
	require.Eventually(t, func() bool { p.tick(); return p.b.total() == windowConnXfer }, 10*time.Second, time.Millisecond)
	p.tick()
	assert.Zero(t, p.cw.unread())
}

// A client that has one channel read does not lower the charge of the others, which are full:
// not by the amount, not by the size of its packets, and not over the ticks.
func TestWindowUploadKeepsChargeOfFull(t *testing.T) {
	const full = 8
	for _, size := range []int{100, windowMaxPacketPayload} {
		p := newEmptyPair(t, 1+full, 0)
		go func() { _, _ = io.Copy(io.Discard, p.chans[0]) }()
		before, beside := int64(32<<20), int64(128<<20)
		if size < 1000 {
			before, beside = 2<<20, 8<<20
		}
		<-p.upload(p.client[0], before, size)
		p.tick()
		p.tick()
		for _, ch := range p.client[1:] {
			<-p.upload(ch, windowChannelWindowSize/2, size)
		}
		held := int64(full * windowChannelWindowSize / 2 * windowKNum / windowKDen)
		require.Eventually(t, func() bool { return p.unread() > full*windowChannelWindowSize/2 }, 10*time.Second, time.Millisecond)
		done := p.upload(p.client[0], beside, size)
		for end := false; !end; {
			end = closed(done)
			p.tick()
			assert.GreaterOrEqual(t, p.b.total(), held, "packets of %d", size)
		}
	}
}

// Over the limit the channel that holds the input is shed, not a terminal beside it that is
// charged for the same input, and with it the connection is under the limit.
func TestWindowShedsTheHolder(t *testing.T) {
	const terminals = 10
	b := newTestBudget(3 << 20)                            // a full window is charged with 3.2 MiB
	b.lastReco.Store(time.Now().Add(time.Hour).UnixNano()) // no pass by the input itself
	p := newEmptyPairIn(t, b, 1+terminals, 0)
	for _, ch := range p.chans[1:] {
		go func() { _, _ = io.Copy(io.Discard, ch) }()
	}
	<-p.upload(p.client[0], windowChannelWindowSize, windowMaxPacketPayload)
	require.Eventually(t, func() bool { return p.unread() > windowChannelWindowSize }, 10*time.Second, time.Millisecond)
	for i, ch := range p.chans {
		ch.slotted.Store(true)
		if i > 0 {
			ch.lastEmpty.Store(time.Now().UnixNano())
		}
	}
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Equal(t, []uint64{p.chans[0].seq}, seqs(channels))
	assert.Empty(t, conns)
	channels, conns = b.recomputeAndEvict(time.Now())
	assert.Empty(t, channels)
	assert.Empty(t, conns)
}

// A person over a quarter of the limit loses the channel that holds the input, and not the
// terminals beside it when others keep the budget over the limit: they give nothing back.
func TestWindowShedsNothingForNothing(t *testing.T) {
	b, alice := heldBudget(), uuid.New() // a quarter is 12 MiB
	input := func(person uuid.UUID, wire int64, channels int) (first *windowChannel) {
		cw := &connWindow{}
		for i := range channels {
			ch := newWindowChannel(nil, cw, b, person)
			ch.slotted.Store(true)
			if i == 0 {
				first = ch
			} else {
				ch.lastEmpty.Store(time.Now().UnixNano())
			}
		}
		cw.wireIn.Store(wire)
		return first
	}
	holder := input(alice, 8<<20, 11)
	for range 8 {
		input(uuid.New(), 6<<20, 1)
	}
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Equal(t, []uint64{holder.seq}, seqs(channels))
	assert.Empty(t, conns)
}

// Of two connections of a person the one that holds the most loses its channel first, and not a
// terminal of the other one that is charged for the input beside it.
func TestWindowShedsTheBiggestOfTwoConnections(t *testing.T) {
	b, alice := newTestBudget(16<<20), uuid.New()
	conn := func(wire int64, channels int) *windowChannel {
		cw := &connWindow{}
		cw.chans.Store(int64(channels))
		first := newWindowChannel(nil, cw, b, alice)
		for range channels - 1 {
			newWindowChannel(nil, cw, b, alice)
		}
		cw.wireIn.Store(100<<20 + wire) // all but wire was read, by the first
		cw.payloadRead.Store(100 << 20)
		first.readSinceEmpty.Store(100 << 20)
		for ch := range b.conns[cw].channels {
			ch.slotted.Store(true)
			ch.lastEmpty.Store(time.Now().UnixNano())
		}
		return first
	}
	conn(2<<20, 11)
	holder := conn(9<<20, 1)
	channels, _ := b.recomputeAndEvict(time.Now())
	assert.Equal(t, []uint64{holder.seq}, seqs(channels))
}

func seqs(channels []*windowChannel) []uint64 {
	var out []uint64
	for _, ch := range channels {
		out = append(out, ch.seq)
	}
	return out
}

// Padding goes out of the bound only when nothing waits anywhere: not beside a channel that the
// budget does not know yet, and not beside a shed one that is still read away.
func TestWindowSettlesOnlyWhenAllIsEmpty(t *testing.T) {
	for name, tc := range map[string]struct{ chans, shed, unread int64 }{
		"all are empty":           {chans: 1, unread: 0},
		"one is not in it yet":    {chans: 2, unread: 1000},
		"a shed one is read away": {chans: 1, shed: 1, unread: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			b, cw := newTestBudget(1<<40), &connWindow{}
			cw.chans.Store(tc.chans)
			cw.wireIn.Store(1000)
			newWindowChannel(nil, cw, b, uuid.Nil)
			cw.shed = tc.shed
			b.sweep(time.Now())
			assert.Equal(t, tc.unread, cw.unread())
		})
	}
}

// What the discard still reads of a channel that is out of the count does not lower the charge of
// a channel that opened after it.
func TestWindowDiscardIsNoNeighbour(t *testing.T) {
	b, cw := newTestBudget(1<<40), &connWindow{}
	old := newWindowChannel(quietChannel{inputChannel{in: &slowInput{left: windowChannelWindowSize, size: 1000}}}, cw, b, uuid.Nil)
	cw.wireIn.Add(windowChannelWindowSize)
	old.over(true) // the session closed it and x/crypto ended it
	cw.chans.Add(1)
	next := newWindowChannel(nil, cw, b, uuid.Nil)
	_, err := io.Copy(io.Discard, old)
	require.NoError(t, err)
	cw.wireIn.Add(windowChannelWindowSize)
	assert.GreaterOrEqual(t, next.occupancy(), int64(windowChannelWindowSize*windowKNum/windowKDen))
	assert.GreaterOrEqual(t, b.total(), int64(windowChannelWindowSize*windowKNum/windowKDen))
}
