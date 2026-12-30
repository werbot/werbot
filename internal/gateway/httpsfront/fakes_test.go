package httpsfront

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// fakeControl serves the TLS state and redeems codes like the server: a
// code works once, only with its state.
type fakeControl struct {
	mu         sync.Mutex
	state      TLSState
	tlsErr     error
	tlsHits    int
	tlsBlock   bool              // TLS waits for its context to end
	codes      map[string]string // code → state
	redeems    []Redeem
	redeemErr  error // every redeem fails with it
	expires    time.Time
	checks     int           // CheckAppSession calls
	checkErr   error         // CheckAppSession answer
	checkGate  chan struct{} // non-nil: CheckAppSession waits for it to close or its context to end
	checking   int           // CheckAppSession calls in progress
	checkMost  int           // the most of them at one time
	revokes    [][32]byte    // RevokeAppSession calls
	revokeErr  error         // RevokeAppSession answer
	revokeNil  bool          // RevokeAppSession finds no live app session
	redeemGate chan struct{} // non-nil: RedeemAppCode waits for it to close
}

// RevokeAppSession records the hash and answers revoked (not with
// revokeNil), or revokeErr.
func (c *fakeControl) RevokeAppSession(_ context.Context, hash [32]byte) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revokeErr != nil {
		return false, c.revokeErr
	}
	c.revokes = append(c.revokes, hash)
	return !c.revokeNil, nil
}

func (c *fakeControl) revoked() [][32]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][32]byte(nil), c.revokes...)
}

func (c *fakeControl) TLS(ctx context.Context) (TLSState, error) {
	c.mu.Lock()
	c.tlsHits++
	s, err, block := c.state, c.tlsErr, c.tlsBlock
	c.mu.Unlock()
	if block {
		<-ctx.Done()
		return TLSState{}, ctx.Err()
	}
	return s, err
}

func (c *fakeControl) CheckAppSession(ctx context.Context, _ [32]byte, _ netip.Addr) error {
	c.mu.Lock()
	c.checks++
	c.checking++
	c.checkMost = max(c.checkMost, c.checking)
	gate := c.checkGate
	c.mu.Unlock()
	var ended error
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			ended = ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checking--
	if ended != nil {
		return ended
	}
	return c.checkErr
}

// counts are the CheckAppSession calls so far, in progress and the most in
// progress at one time.
func (c *fakeControl) counts() (all, now, most int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checks, c.checking, c.checkMost
}

func (c *fakeControl) set(f func(c *fakeControl)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

func (c *fakeControl) RedeemAppCode(_ context.Context, r Redeem) (string, time.Time, error) {
	c.mu.Lock()
	gate := c.redeemGate
	c.mu.Unlock()
	if gate != nil {
		<-gate
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.redeems = append(c.redeems, r)
	if c.redeemErr != nil {
		return "", time.Time{}, c.redeemErr
	}
	if r.AccessToken != "" {
		if !strings.HasPrefix(r.AccessToken, "app-token-") {
			return "", time.Time{}, ErrDenied
		}
		return r.AccessToken, c.expires, nil
	}
	if want, ok := c.codes[r.Code]; !ok || want != r.State || r.ResourceID != grafana.ResourceID {
		return "", time.Time{}, errors.New("app login code is not valid")
	}
	delete(c.codes, r.Code)
	return "app-token-" + r.Code, c.expires, nil
}

func (c *fakeControl) setState(s TLSState, err error) {
	c.set(func(c *fakeControl) { c.state, c.tlsErr = s, err })
}

func (c *fakeControl) redeemed() []Redeem {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Redeem(nil), c.redeems...)
}

// fakeSessions opens a session per call whose handler answers "app <name>";
// a token starting "ended-" has no live app session, any other token not
// starting "app-token-" is refused.
type fakeSessions struct {
	mu       sync.Mutex
	opens    []string // "<resource name> <token>"
	ends     []error
	calls    int // requests the handlers served
	gate     chan struct{}
	noStart  bool  // the session started without a handler
	openErr  error // every open fails with it
	live     []Session
	headers  []http.Header // of the requests the handlers served
	ending   chan struct{} // non-nil: End waits for it to close
	linger   chan struct{} // non-nil: an ended session is over (Done) only once it closes
	flooding chan struct{} // closed when a request of /flood starts writing without end
}

// endAll ends every session it opened, as the gateway does on drain.
func (s *fakeSessions) endAll(cause error) {
	s.mu.Lock()
	live := s.live
	s.mu.Unlock()
	for _, l := range live {
		l.End(cause)
	}
}

func (s *fakeSessions) Open(_ context.Context, rt Route, token string, _ netip.Addr) (Session, error) {
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opens = append(s.opens, rt.Name+" "+token)
	if s.openErr != nil {
		return Session{}, s.openErr
	}
	if strings.HasPrefix(token, "ended-") {
		return Session{}, ErrAppSessionEnded
	}
	if len(token) < len("app-token-") || token[:len("app-token-")] != "app-token-" {
		return Session{}, ErrDenied
	}
	done := make(chan struct{})
	var once sync.Once
	sess := Session{Done: done, End: func(cause error) {
		once.Do(func() {
			if s.ending != nil {
				<-s.ending
			}
			s.mu.Lock()
			s.ends = append(s.ends, cause)
			s.mu.Unlock()
			if s.linger == nil {
				close(done)
				return
			}
			go func() { <-s.linger; close(done) }()
		})
	}}
	s.live = append(s.live, sess)
	if !s.noStart {
		sess.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.calls++
			s.headers = append(s.headers, r.Header.Clone())
			flooding := s.flooding
			s.mu.Unlock()
			if r.URL.Path == "/flood" {
				flood(w, flooding)
				return
			}
			if r.URL.Path == "/stream" { // open as long as the session
				<-done
				return
			}
			_, _ = io.WriteString(w, "app "+rt.Name)
		})
	}
	return sess, nil
}

func (s *fakeSessions) snapshot() (opens []string, ends []error, calls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opens...), append([]error(nil), s.ends...), s.calls
}

// flood writes to w until the write fails; it closes started once writing.
func flood(w http.ResponseWriter, started chan struct{}) {
	chunk := make([]byte, 32<<10)
	close(started)
	for {
		if _, err := w.Write(chunk); err != nil {
			return
		}
	}
}
