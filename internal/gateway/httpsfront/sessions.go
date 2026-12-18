package httpsfront

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/netip"
	"sync"
	"time"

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

	mu      sync.Mutex
	checked time.Time // the last check of its app session on the server
	flight  *flight   // the check in progress; nil: none
}

// flight is a check of an app session on the server that the requests
// finding it due share.
type flight struct {
	done chan struct{}
	err  error // read after done is closed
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
// one token share it, and the first one opens it. A session last checked
// CheckTTL ago is checked on the server again.
func (f *Front) session(ctx context.Context, rt Route, tok token, ip netip.Addr) (Session, error) {
	k := sessionKey{resource: rt.ResourceID, token: sha256.Sum256([]byte(tok.value))}
	e, err := f.entryOf(k, rt, tok, ip)
	if err != nil {
		return Session{}, err
	}
	select {
	case <-e.ready:
	case <-ctx.Done():
		return Session{}, ctx.Err()
	}
	if e.err != nil {
		return Session{}, e.err
	}
	if err := f.recheck(ctx, e, k.token, ip); err != nil {
		return Session{}, err
	}
	return e.s, nil
}

// entryOf is the live entry of k, or a new one whose open starts; a new
// access token (TokenHeader) first takes an attempt of its client's budget
// (errTooMany past it).
func (f *Front) entryOf(k sessionKey, rt Route, tok token, ip netip.Addr) (*entry, error) {
	f.liveMu.Lock()
	defer f.liveMu.Unlock()
	if e, ok := f.live[k]; ok && !e.ended() {
		return e, nil
	}
	if tok.header && !f.fails.take(ip, f.now()) {
		return nil, errTooMany
	}
	f.sweep()
	e := &entry{ready: make(chan struct{})}
	f.live[k] = e
	go f.open(e, rt, tok, ip)
	return e, nil
}

// recheck checks the app session of e on the server once CheckTTL passed
// since the last check. The requests that find it due share one check and
// each waits only as long as its own context. An app session the server no
// longer has ends the session (ErrAppSessionEnded: the browser logs in
// again); any other refusal ends it too and answers ErrDenied; an
// unreachable server keeps it (ErrNotReady).
func (f *Front) recheck(ctx context.Context, e *entry, hash [32]byte, ip netip.Addr) error {
	e.mu.Lock()
	if f.now().Sub(e.checked) < CheckTTL {
		e.mu.Unlock()
		return nil
	}
	fl := e.flight
	if fl == nil {
		fl = &flight{done: make(chan struct{})}
		e.flight = fl
		go f.check(e, fl, hash, ip)
	}
	e.mu.Unlock()
	select {
	case <-fl.done:
		return fl.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// check runs the check of fl. It outlives the requests and the front's
// context: a client that goes away, or the drain, is no refusal.
func (f *Front) check(e *entry, fl *flight, hash [32]byte, ip netip.Addr) {
	err := f.ctl.CheckAppSession(context.WithoutCancel(f.base), hash, ip)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotReady):
		err = ErrNotReady
	case errors.Is(err, ErrAppSessionEnded):
		e.s.End(ErrAppSessionEnded)
		err = ErrAppSessionEnded
	default:
		e.s.End(ErrDenied)
		err = ErrDenied
	}
	e.mu.Lock()
	if err == nil {
		e.checked = f.now()
	}
	e.flight = nil
	e.mu.Unlock()
	fl.err = err
	close(fl.done)
}

// endLive ends the live session of the token hash on rt on this instance,
// if there is one, with cause; one still opening is waited for as long as
// ctx allows.
func (f *Front) endLive(ctx context.Context, rt Route, hash [32]byte, cause error) {
	f.liveMu.Lock()
	e, ok := f.live[sessionKey{resource: rt.ResourceID, token: hash}]
	f.liveMu.Unlock()
	if !ok {
		return
	}
	select {
	case <-e.ready:
	case <-ctx.Done():
		return
	}
	if e.err == nil {
		e.s.End(cause)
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

// open opens the session of e: an access token is redeemed first. A session
// without a handler is ended at once: nothing could serve it.
func (f *Front) open(e *entry, rt Route, tok token, ip netip.Addr) {
	var s Session
	err := f.redeemHeader(rt, tok, ip)
	if err == nil {
		s, err = f.sessions.Open(f.base, rt, tok.value, ip)
	}
	if err == nil && s.Handler == nil {
		s.End(ErrNotReady)
		err = ErrNotReady
	}
	e.s, e.err, e.checked = s, err, f.now()
	close(e.ready)
}

// redeemHeader opens the app session of a TokenHeader token on the server;
// a refusal is errUnauthenticated and is charged to the attempt session
// reserved for it.
func (f *Front) redeemHeader(rt Route, tok token, ip netip.Addr) error {
	if !tok.header {
		return nil
	}
	_, _, err := f.ctl.RedeemAppCode(f.base, Redeem{AccessToken: tok.value, ResourceID: rt.ResourceID, ClientIP: ip})
	f.fails.done(ip, f.now(), err != nil && !errors.Is(err, ErrNotReady)) // session took the attempt
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotReady):
		return ErrNotReady
	}
	return errUnauthenticated
}
