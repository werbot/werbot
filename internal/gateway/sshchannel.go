package gateway

import (
	"io"
	"time"

	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
)

// gracefulChannelClose closes ch without stalling the caller, then drains it so x/crypto
// reclaims the buffered packets, running done (may be nil) when the drain finishes. Close
// runs on its own goroutine; if it does not return within grace — the client stopped reading
// its socket, so the close packet cannot be written — the whole connection (conn, may be
// nil) is force-closed to unblock it. Shared by window eviction and, by a later caller, a
// session the gateway ends (expiry/revoke) while the client is not reading its output.
func gracefulChannelClose(ch io.ReadCloser, conn io.Closer, grace time.Duration, done func()) {
	go func() {
		closed := make(chan struct{})
		go func() { _ = ch.Close(); close(closed) }() // may block if the client stopped reading its socket
		select {
		case <-closed: // Close written: let the drain finish in peace, do not kill the connection
		case <-time.After(grace): // Close wedged: force-close the connection to unblock it
			if conn != nil {
				_ = conn.Close()
			}
		}
		_, _ = io.Copy(io.Discard, ch) // reclaim the buffered packets
		if done != nil {
			done()
		}
	}()
}

// earlyChannel accepts a new SSH channel at most once: in Open, for a
// connector with PreSession, or after it.
type earlyChannel struct {
	nc     gossh.NewChannel
	cw     *connWindow   // the connection's byte counters; nil skips the budget
	person uuid.UUID     // the owner, for the budget's per-person aggregation
	ch     gossh.Channel // nil until accepted
	err    error
	done   bool // Accept ran
}

// open accepts the channel on its first call and returns the same channel after.
func (e *earlyChannel) open() (gossh.Channel, error) {
	if !e.done {
		e.done = true
		if raw, reqs, err := e.nc.Accept(); err == nil {
			go gossh.DiscardRequests(reqs)
			wc := newWindowChannel(raw, e.cw, sshWindow, e.person)
			wc.slotted.Store(true) // stream/datagram channels are accepted only after Open reserved a slot
			e.ch = wc
		} else {
			e.err = err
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
