package httpsfront

import (
	"context"
	"crypto/sha256"
	"net/netip"

	"github.com/google/uuid"
)

// sessionKey is one app token on one resource.
type sessionKey struct {
	resource uuid.UUID
	token    [32]byte
}

// entry is a session being opened (ready not yet closed) or open.
type entry struct {
	ready chan struct{}
	s     Session
	err   error
}

// ended reports whether e is opened and its session is over or failed.
func (e *entry) ended() bool {
	select {
	case <-e.ready:
	default:
		return false
	}
	if e.err != nil {
		return true
	}
	select {
	case <-e.s.Done:
		return true
	default:
		return false
	}
}

// session is the live gateway session of the token on rt; the requests of
// one token share it, and the first one opens it.
func (f *Front) session(ctx context.Context, rt Route, token string, ip netip.Addr) (Session, error) {
	k := sessionKey{resource: rt.ResourceID, token: sha256.Sum256([]byte(token))}
	f.liveMu.Lock()
	e, ok := f.live[k]
	if !ok || e.ended() {
		f.sweep()
		e = &entry{ready: make(chan struct{})}
		f.live[k] = e
		go f.open(e, rt, token, ip)
	}
	f.liveMu.Unlock()
	select {
	case <-e.ready:
		return e.s, e.err
	case <-ctx.Done():
		return Session{}, ctx.Err()
	}
}

// sweep forgets the sessions that are over; the caller holds liveMu.
// ponytail: a scan of the live sessions per open; opens are once per token
// and session, index by end time if that shows in profiles.
func (f *Front) sweep() {
	for k, e := range f.live {
		if e.ended() {
			delete(f.live, k)
		}
	}
}

// open opens the session of e. A session without a handler is ended at
// once: nothing could serve it.
func (f *Front) open(e *entry, rt Route, token string, ip netip.Addr) {
	s, err := f.sessions.Open(f.base, rt, token, ip)
	if err == nil && s.Handler == nil {
		s.End(ErrNotReady)
		err = ErrNotReady
	}
	e.s, e.err = s, err
	close(e.ready)
}
