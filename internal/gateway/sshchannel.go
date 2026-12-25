package gateway

import (
	"io"

	gossh "golang.org/x/crypto/ssh"
)

// earlyChannel accepts a new SSH channel at most once: in Open, for a
// connector with PreSession, or after it.
type earlyChannel struct {
	nc     gossh.NewChannel
	client *sshClient
	ch     gossh.Channel // nil until accepted
	err    error
	done   bool // Accept ran
}

// open accepts the channel on its first call and returns the same channel after.
func (e *earlyChannel) open() (gossh.Channel, error) {
	if !e.done {
		e.done = true
		ch, reqs, err := e.nc.Accept()
		if e.err = err; err == nil {
			go gossh.DiscardRequests(reqs)
			e.client.ch = e.client.channel(ch)
			e.ch = e.client.ch
		}
	}
	return e.ch, e.err
}

// accept is OpenRequest.Accept.
func (e *earlyChannel) accept() (io.ReadWriteCloser, error) {
	ch, err := e.open()
	if err != nil {
		return nil, err
	}
	return ch, nil
}

// reject refuses the channel with text as Prohibited; a channel already
// accepted is closed instead (Ruling G4).
func (e *earlyChannel) reject(text string) {
	if !e.done {
		_ = e.nc.Reject(gossh.Prohibited, text)
		return
	}
	if e.ch != nil {
		_ = e.ch.Close()
	}
}

// attach hands ch to s by kind; a stream Open accepted already stays s.Stream.
func attach(s *Session, kind Kind, ch gossh.Channel) {
	switch {
	case kind == KindDatagram:
		s.Datagram = &channelDatagrams{ch: ch}
	case s.Stream == nil:
		s.Stream = ch
	}
}

// openForwarded opens a forwarded-tcpip channel for b on conn to client, from origin addr:port.
func openForwarded(conn gossh.Conn, client *sshClient, b bindAddr, addr string, port uint32) (io.ReadWriteCloser, error) {
	client.calls.Add(1) // the client confirms the channel
	defer client.calls.Add(-1)
	var ch gossh.Channel
	var err error
	open := func() {
		var reqs <-chan *gossh.Request
		if ch, reqs, err = conn.OpenChannel("forwarded-tcpip", gossh.Marshal(forwardedTCPIP{b.Host, b.Port, addr, port})); err == nil {
			go gossh.DiscardRequests(reqs)
		}
	}
	tooLate := func() {
		if err == nil {
			_ = ch.Close()
		}
	}
	if !client.do(open, tooLate) {
		return nil, io.ErrClosedPipe
	}
	if err != nil {
		return nil, err
	}
	c := client.channel(ch)
	if closed(client.left) { // confirmed at the last moment: its connector is gone
		return nil, c.Close()
	}
	return c, nil
}
