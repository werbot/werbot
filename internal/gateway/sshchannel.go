package gateway

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// gracefulChannelClose closes ch without stalling the caller, then drains it so x/crypto
// reclaims the buffered packets, running done once the buffer is empty. Close
// runs on its own goroutine; if it does not return within grace — the client stopped reading
// its socket, so the close packet cannot be written — cut (may be nil) force-closes the whole
// connection to unblock it, or returns false and is asked again after another grace.
func gracefulChannelClose(ch io.ReadCloser, cut func() bool, grace time.Duration, done func()) {
	go func() {
		closed := make(chan struct{})
		go func() { _ = ch.Close(); close(closed) }() // may block if the client stopped reading its socket
		for waits := true; waits; {
			select {
			case <-closed: // Close written: let the drain finish in peace, do not kill the connection
				waits = false
			case <-time.After(grace): // Close wedged: force-close the connection to unblock it
				waits = cut != nil && !cut()
			}
		}
		// reclaim the buffered packets and what the client still sends, until it answers the
		// close. It may never do that: the buffer is empty after a short read, at once, and when a
		// read waits: Close is written, so no read sends a window adjust any more
		// (sshwindowempty.go). After grace only what arrived since is in it. The size is one that
		// no window is a multiple of; it stays as long as the client does not answer.
		empty := sync.OnceFunc(done)
		defer empty()
		waits := time.AfterFunc(windowDrainIdle, empty)
		defer waits.Stop()
		defer time.AfterFunc(grace, empty).Stop()
		buf := make([]byte, 1000)
		for {
			waits.Reset(windowDrainIdle)
			n, err := ch.Read(buf)
			waits.Stop()
			if err != nil {
				return
			}
			if n < len(buf) {
				empty()
			}
		}
	}()
}

// earlyChannel accepts a new SSH channel at most once: in Open, for a
// connector with PreSession, or after it.
type earlyChannel struct {
	nc     gossh.NewChannel
	ctx    ssh.Context
	client *sshClient
	gone   chan struct{} // closed once the client closed the accepted channel
	ch     gossh.Channel // nil until accepted
	err    error
	done   bool // Accept ran
}

// open accepts the channel on its first call and returns the same channel after.
func (e *earlyChannel) open() (gossh.Channel, error) {
	if !e.done {
		e.done = true
		ch, reqs, err := acceptWindow(e.ctx, e.nc, e.client)
		if e.err = err; err == nil {
			ch.slotted.Store(true) // stream/datagram channels are accepted only after Open reserved a slot
			go func() {
				defer close(e.gone)
				ch.discard(reqs)
			}()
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

// errForwardsFull refuses a connection to a remote forward: too many are open on the SSH
// connection.
var errForwardsFull = errors.New("ssh: too many connections to the remote forwards")

// openForwarded opens a forwarded-tcpip channel for b on conn, the connection of ctx, to client, from origin addr:port.
func openForwarded(ctx ssh.Context, conn gossh.Conn, client *sshClient, b bindAddr, addr string, port uint32) (io.ReadWriteCloser, error) {
	client.calls.Add(1) // the client confirms the channel
	defer client.calls.Add(-1)
	cw := connWindowOf(ctx)
	var ch *windowChannel
	var err error
	open := func() {
		if !cw.takeForwarded() {
			err = errForwardsFull
			return
		}
		var raw gossh.Channel
		var reqs <-chan *gossh.Request
		if raw, reqs, err = conn.OpenChannel("forwarded-tcpip", gossh.Marshal(forwardedTCPIP{b.Host, b.Port, addr, port})); err != nil {
			cw.leaveForwarded()
			return
		}
		ch = holdWindow(ctx, raw, client)
		ch.uncount = cw.leaveForwarded
		ch.origin.Store(bindAddr{addr, port}.String())
		ch.slotted.Store(true) // it runs under the slot of the remote forward
		go ch.discard(reqs)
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
