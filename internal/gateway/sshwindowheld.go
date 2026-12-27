package gateway

// Each channel is charged for all input of its connection since it was last empty that no
// neighbour took, so one input is in the charge of several. Together they hold at most what
// the connection sent and nobody read.

// unread is the most that can wait in all channels of the connection, with its framing. It loads
// wireIn last: what arrives meanwhile only adds.
func (cw *connWindow) unread() int64 {
	gone := cw.overhead.Load() + cw.taken()
	return max(cw.wireIn.Load()-gone, 0)
}

// taken is what of wireIn is gone with all that was taken so far, at least.
func (cw *connWindow) taken() int64 {
	read := cw.payloadRead.Load()
	return read + read/windowMaxPacketPayload*windowMinFrame + cw.dropped.Load()
}

// held is what the open channels of the connection are charged with together. What was shed
// has its own charge (measureShedLocked). Caller holds b.mu.
func (t *connTrack) held() int64 {
	var sum int64
	for ch := range t.channels {
		sum += ch.occupancy()
	}
	return min(sum, max(t.cw.unread()*windowKNum/windowKDen-t.cw.shed, 0))
}

// settle takes the other framing and the control messages out of the bound when all channels are
// empty: nothing of them waits. chans also has the channels that t does not know yet or no
// longer. Caller holds b.mu.
func (t *connTrack) settle() {
	wire := t.cw.wireIn.Load() // before the channels, the reads after them: in doubt the bound stays higher
	empty := t.cw.chans.Load() == int64(len(t.channels)) && t.cw.shed == 0
	for ch := range t.channels {
		empty = empty && ch.occupancy() == 0
	}
	if empty {
		t.cw.overhead.Store(max(wire-t.cw.taken(), 0))
	}
}

// windowMark is what a channel and its connection had received and read at the end of a Read.
type windowMark struct{ wire, connRead, others, sinceEmpty, read int64 }

// moveBaseline moves the baseline of a channel that is never seen empty. It holds no more than a
// window, and it reads in order: after a window of reads all it held at the mark is gone, and
// what it holds now came later. So the framing of a long upload does not add up. Until the
// next proof that it is empty the channel is charged with up to a window too much; held bounds
// that by what its connection sent and nobody read. Caller holds c.reading.
func (c *windowChannel) moveBaseline() {
	m := c.mark
	if c.read.Load()-m.read < windowChannelWindowSize {
		return
	}
	if m.wire > c.baseline.Load() { // not empty since the mark
		c.readSinceEmpty.Add(-m.sinceEmpty - windowChannelWindowSize) // that much may be from before the mark
		c.others0.Store(m.others + 1)                                 // and occupancy takes it for a neighbour's
		c.connRead0.Store(m.connRead)
		c.baseline.Store(m.wire)
	}
	c.mark = windowMark{wire: c.cw.wireIn.Load()} // first: what a neighbour reads meanwhile stays in the charge
	c.mark.connRead, c.mark.others = c.cw.payloadRead.Load(), max(c.cw.chans.Load()-1, 0)
	c.mark.sinceEmpty, c.mark.read = c.readSinceEmpty.Load(), c.read.Load()
}
