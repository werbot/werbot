package gateway

import "time"

// The client answers the close of a channel. Until then x/crypto keeps the channel, and so
// do the counts (windowChannel.leave). A connection may hold windowMaxUnanswered of them for
// longer than windowAnswerGrace.

// awaitAnswer starts the time the client has to answer the close of ch.
func (c *connIdle) awaitAnswer(ch *windowChannel) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.answer == nil && !ch.ended.Load() {
		ch.answer = time.AfterFunc(c.answer, func() { c.unanswered(ch) })
	}
}

// unanswered counts ch among the channels whose close waited too long for it. Past the
// bound the connection closes.
func (c *connIdle) unanswered(ch *windowChannel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.ended.Load() {
		return
	}
	ch.late = true
	if c.late++; c.late > windowMaxUnanswered {
		c.last = ch.client.Load()
		c.cutLeft("too many channels wait for the client")
	}
}

// closeAnswered ends the wait for the answer to the close of ch.
func (c *connIdle) closeAnswered(ch *windowChannel) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.answer != nil {
		ch.answer.Stop()
	}
	if ch.late {
		c.late--
	}
}
