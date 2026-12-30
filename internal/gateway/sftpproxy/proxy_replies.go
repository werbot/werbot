package sftpproxy

import (
	"io"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// ownCall sends the gateway's own one-path request of type typ and waits for
// the target's reply.
func (p *proxy) ownCall(typ byte, path string) (reply, error) {
	p.mu.Lock()
	id := p.newID()
	p.pending[id] = &call{own: true}
	p.mu.Unlock()
	if err := writePacket(p.target, packet{typ: typ, id: id, body: appendString(nil, path)}); err != nil {
		return reply{}, err
	}
	select {
	case rp := <-p.own:
		return rp, nil
	case <-p.closed:
		return reply{}, errClosed
	}
}

// newID is the next request id not in flight; mu is held.
func (p *proxy) newID() uint32 {
	for {
		p.lastID++
		if _, used := p.pending[p.lastID]; !used {
			return p.lastID
		}
	}
}

// awaitRoom waits while MaxInFlight client requests await their answers; false
// once the session is closed.
func (p *proxy) awaitRoom() bool {
	for {
		p.mu.Lock()
		full := p.inflight == MaxInFlight
		p.mu.Unlock()
		if !full {
			return true
		}
		select {
		case <-p.room:
		case <-p.closed:
			return false
		}
	}
}

// drain waits until every forwarded client request is answered.
func (p *proxy) drain() error {
	p.mu.Lock()
	p.clientEOF = true
	p.checkDrained()
	p.mu.Unlock()
	select {
	case <-p.drained:
	case <-p.closed:
	}
	return nil
}

// checkDrained marks the session drained after the client's end once no
// client request awaits its reply and none is being written; mu is held.
func (p *proxy) checkDrained() {
	if p.clientEOF && p.inflight == 0 && !p.answering {
		p.drainOne.Do(func() { close(p.drained) })
	}
}

// fromTarget routes the target's replies: own ones to the waiting check,
// the rest to the client under the client's id.
func (p *proxy) fromTarget() error {
	var buf []byte
	for {
		pk, frame, err := readPacket(p.target, buf)
		buf = frame
		switch {
		case err == io.EOF: //nolint:errorlint // readPacket returns io.EOF itself
			return nil
		case err != nil:
			return err
		}
		r, err := parseResponse(pk)
		if err != nil {
			return err
		}
		if err := p.answer(pk, frame, r); err != nil {
			return err
		}
	}
}

// take takes the request that pk (r parsed) answers out of those in flight; e is
// its line when it has one.
func (p *proxy) take(pk packet, r response) (c *call, ok bool, e *dbproxy.Entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok = p.pending[pk.id]
	delete(p.pending, pk.id)
	if ok && !c.own {
		e = p.account(c, pk.typ, r)
	}
	return c, ok, e
}

// answer handles the reply pk (r parsed, frame its bytes): a reply to no
// request in flight is ErrMalformed.
func (p *proxy) answer(pk packet, frame []byte, r response) error {
	c, ok, e := p.take(pk, r)
	switch {
	case !ok:
		return ErrMalformed
	case c.own:
		p.own <- reply{pk.typ, r}
		return nil
	case e != nil:
		p.g.Log(*e)
	}
	setID(frame, c.clientID)
	p.mu.Lock()
	p.inflight-- // before the write: a client that has the answer may send its next request
	p.answering = true
	p.mu.Unlock()
	select {
	case p.room <- struct{}{}:
	default: // the client reader has not taken the last one yet
	}
	p.wmu.Lock()
	_, err := p.client.Write(frame)
	p.wmu.Unlock()
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.answering = false
	p.checkDrained()
	p.mu.Unlock()
	return nil
}
