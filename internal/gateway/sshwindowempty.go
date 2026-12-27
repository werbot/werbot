package gateway

import "time"

// A Read that waits is no proof of an empty buffer. x/crypto v0.60.0 sends the window adjust
// inside Read, after it took the data, and waits there with a full buffer when the client takes
// nothing or leaves a key exchange open. It holds writeMu of the channel meanwhile, and a write
// of no bytes takes writeMu and sends nothing (ssh/channel.go: writePacket, WriteExtended). So
// when such a write returned and the same Read still waits, the Read waits for data.

// maybeResetBlocked resets the baseline when a Read has been waiting for data since the
// previous tick. A STUCK channel is NOT in a Read (its relay is blocked downstream on
// target.Write), so this does not fire for it and it is charged. In doubt the charge stays.
// Called from the sweeper tick.
func (c *windowChannel) maybeResetBlocked() {
	seq := c.readSeq.Load()
	waits := seq == c.lastTickSeq.Load() && c.inRead.Load()
	c.lastTickSeq.Store(seq)
	switch {
	case !waits:
	case c.occupancy() == 0:
		c.lastEmpty.Store(time.Now().UnixNano())
	case c.asking.CompareAndSwap(false, true):
		go c.resetIfEmpty(seq) // it waits as long as the client takes nothing
	}
}

// resetIfEmpty resets the baseline to now when Read number seq waits for data.
func (c *windowChannel) resetIfEmpty(seq uint64) {
	defer c.asking.Store(false)
	wire := c.cw.wireIn.Load() // before the reads, as in startBaseline
	others, read := max(c.cw.chans.Load()-1, 0), c.cw.payloadRead.Load()
	for range 2 { // the first may overtake a Read that waits for writeMu, the second practically does not: a mutex promises no order
		if !c.writeNothing() {
			return
		}
	}
	time.Sleep(windowDrainIdle) // a Read whose adjust just went out returns meanwhile
	if c.readSeq.Load() == seq && c.inRead.Load() {
		c.readSinceEmpty.Store(0)
		c.others0.Store(others)
		c.connRead0.Store(read)
		c.baseline.Store(wire)
		c.lastEmpty.Store(time.Now().UnixNano())
	}
}

// writeNothing takes writeMu once; false after CloseWrite, which ends every write.
func (c *windowChannel) writeNothing() bool {
	c.ending.Lock()
	defer c.ending.Unlock()
	_, err := c.Write(nil)
	return err == nil
}

// CloseWrite and writeNothing go one after the other: the library does not lock the flag that
// they share. Each of them waits for writeMu anyway.
func (c *windowChannel) CloseWrite() error {
	c.ending.Lock()
	defer c.ending.Unlock()
	return c.Channel.CloseWrite()
}
