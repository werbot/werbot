package kubeproxy

import "encoding/binary"

// carrier follows one direction of a port-forward and tells the bytes that carry
// something from the pings, which kubectl sends every few seconds: a port-forward
// nobody uses must reach the idle limit of its session.
type carrier struct {
	webSocket bool // the bytes are messages of a WebSocket
	spdy      bool // they are SPDY/3.1, or the messages are

	msg     [14]byte // the header of a message, with its key
	msgHave int      // bytes of msg read
	msgSkip uint64   // payload bytes of the message still to pass
	key     [4]byte  // the payload is masked with; 0: it is not
	at      int      // the byte of key for the next byte

	frame [8]byte // the header of a SPDY frame
	have  int     // bytes of frame read
	skip  uint32  // payload bytes of the frame still to pass
}

// carries advances over p, the next bytes, and reports whether some of them are of
// something else than a ping.
func (c *carrier) carries(p []byte) (some bool) {
	if !c.webSocket {
		return c.payload(p)
	}
	for len(p) > 0 {
		if c.msgSkip > 0 {
			k := int(min(uint64(len(p)), c.msgSkip))   //nolint:gosec // at most len(p)
			if c.msg[0]&0x0f < 8 && c.payload(p[:k]) { // 8 and above: a ping, a pong or the end
				some = true
			}
			c.msgSkip, p = c.msgSkip-uint64(k), p[k:]
			continue
		}
		c.msg[c.msgHave] = p[0]
		c.msgHave, p = c.msgHave+1, p[1:]
		if c.msgHave >= 2 && c.msgHave == c.msgHeader() {
			c.startMessage()
		}
	}
	return some
}

// msgHeader is the length of the header in msg, whose first two bytes are read.
func (c *carrier) msgHeader() int {
	n := 2
	switch c.msg[1] & 0x7f {
	case 126:
		n += 2
	case 127:
		n += 8
	}
	if c.msg[1]&0x80 != 0 {
		n += len(c.key)
	}
	return n
}

func (c *carrier) startMessage() {
	switch n := c.msg[1] & 0x7f; n {
	case 126:
		c.msgSkip = uint64(binary.BigEndian.Uint16(c.msg[2:]))
	case 127:
		c.msgSkip = binary.BigEndian.Uint64(c.msg[2:])
	default:
		c.msgSkip = uint64(n)
	}
	c.key, c.at = [4]byte{}, 0
	if c.msg[1]&0x80 != 0 {
		copy(c.key[:], c.msg[c.msgHave-len(c.key):])
	}
	c.msgHave = 0
}

// payload is carries of p without the messages around it.
func (c *carrier) payload(p []byte) (some bool) {
	if !c.spdy {
		return len(p) > 0
	}
	for i := 0; i < len(p); {
		if c.skip > 0 {
			k := min(uint64(len(p)-i), uint64(c.skip))
			c.skip, i, c.at = c.skip-uint32(k), i+int(k), (c.at+int(k))%len(c.key) //nolint:gosec // k is at most either
			some = some || !c.ping()
			continue
		}
		c.frame[c.have] = p[i] ^ c.key[c.at]
		c.have, i, c.at = c.have+1, i+1, (c.at+1)%len(c.key)
		if c.have == len(c.frame) {
			c.have, c.skip = 0, binary.BigEndian.Uint32(c.frame[4:])&0xffffff
			some = some || !c.ping()
		}
	}
	return some
}

// ping reports whether the frame whose header is in frame is a ping.
func (c *carrier) ping() bool {
	return c.frame[0]&0x80 != 0 && binary.BigEndian.Uint16(c.frame[2:]) == spdyPing
}
