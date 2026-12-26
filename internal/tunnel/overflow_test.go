package tunnel

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// overflowStand is one gateway instance whose stream waits in its first resend until free.
type overflowStand struct {
	*bench
	rt   *realtimeFake
	fm   *fakeMFA
	g    *gw
	hold chan struct{}
}

func newOverflowStand(t *testing.T) *overflowStand {
	t.Helper()
	b, rt, fm := newMFABench(t, nil)
	b.hub.debounce = 20 * time.Millisecond
	s := &overflowStand{bench: b, rt: rt, fm: fm, g: b.instance(t, b.org, uuid.New()), hold: make(chan struct{})}
	rt.set(func(r *realtimeFake) { r.pendHold = s.hold })
	return s
}

// reads is how often a stream asked for the pending terminations.
func (s *overflowStand) reads() (n int) {
	s.rt.set(func(r *realtimeFake) { n = len(r.pendCalls) })
	return n
}

func (s *overflowStand) free() {
	s.rt.set(func(r *realtimeFake) { r.pendHold = nil })
	close(s.hold)
}

// tell stores more news of kinds than the queue of the stream holds, as their transactions
// do, and brings the notifications while the stream is stuck. It returns the messages that
// the gateway must get.
func (s *overflowStand) tell(t *testing.T, kinds ...ctlKind) map[string]bool {
	t.Helper()
	eventually(t, func() bool { return s.reads() == 1 }, "the stream waiting in its first resend")
	want, payloads := map[string]bool{}, map[ctlKind][]string{}
	for range ControlQueueSize + 36 {
		for _, k := range kinds {
			id := uuid.New()
			switch k {
			case approvalDecided:
				want["approval "+id.String()] = true
				s.f.approvals.with(func(a *fakeApprovals) {
					a.byID[id] = Approval{ID: id, Status: "approved"}
					a.decided = append(a.decided, a.byID[id])
				})
			case mfaConfirmed:
				want["mfa "+id.String()] = true
				s.fm.with(func(m *fakeMFA) { m.confirmed = append(m.confirmed, id) })
			default:
				want["terminate "+id.String()] = true
				s.rt.set(func(r *realtimeFake) { r.pending = append(r.pending, id) })
			}
			payloads[k] = append(payloads[k], s.g.InstanceID.String()+":"+id.String())
		}
	}
	hooks := map[ctlKind]func(string){approvalDecided: s.hub.ApprovalDecided, mfaConfirmed: s.hub.MFAConfirmed, terminate: s.hub.SessionTerminate}
	start := time.Now()
	for k, ps := range payloads {
		for _, p := range ps {
			hooks[k](p)
		}
	}
	if d := time.Since(start); d >= 100*time.Millisecond {
		t.Fatalf("the listener took %v with the stream stuck", d)
	}
	return want
}

// wantAll waits until the stream has brought all of want.
func wantAll(t *testing.T, msgs <-chan *gatewayv1.ConnectResponse, errc <-chan error, want map[string]bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case m := <-msgs:
			delete(want, "approval "+m.GetApprovalDecided().GetApprovalId())
			delete(want, "mfa "+m.GetMfaConfirmed().GetChallengeId())
			delete(want, "terminate "+m.GetTerminate().GetSessionId())
		case err := <-errc:
			t.Fatalf("stream closed with %d messages missing: %v", len(want), err)
		case <-deadline:
			t.Fatalf("%d messages never came", len(want))
		}
	}
}

// More news than the queue of a stream holds, of one kind or of all, leave the stream open,
// and all of them reach the gateway on it.
func TestOverflowKeepsStream(t *testing.T) {
	for name, kinds := range map[string][]ctlKind{
		"terminations": {terminate}, "decisions": {approvalDecided}, "second factors": {mfaConfirmed},
		"all": {approvalDecided, mfaConfirmed, terminate},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOverflowStand(t)
			msgs, errc := rawConn(t, s.g)
			firstSnapshot(t, msgs)
			want := s.tell(t, kinds...)
			s.free()
			wantAll(t, msgs, errc, want)
			select {
			case err := <-errc:
				t.Fatalf("stream closed: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// A stream that breaks in the moment of the overflow loses nothing either: the next stream
// of the instance brings all of it.
func TestOverflowAndBreak(t *testing.T) {
	for range 5 {
		s := newOverflowStand(t)
		msgs, errc := rawConn(t, s.g)
		firstSnapshot(t, msgs)
		want := s.tell(t, approvalDecided, mfaConfirmed, terminate)
		for _, ss := range s.hub.byPool() {
			ss[0].close(unavailable("rebalance"))
		}
		s.free()
		for broken, late := false, time.After(2*time.Second); !broken; {
			select {
			case <-msgs: // some may still come
			case err := <-errc:
				wantCode(t, err, connect.CodeUnavailable, "rebalance")
				broken = true
			case <-late:
				t.Fatal("the stream did not break")
			}
		}
		msgs, errc = rawConn(t, s.g)
		firstSnapshot(t, msgs)
		wantAll(t, msgs, errc, want)
	}
}

// The database does not answer when a stream reads the terminations that did not fit its
// queue: it reads again until the gateway has all of them, on the same stream.
func TestOverflowReadFails(t *testing.T) {
	s := newOverflowStand(t)
	msgs, errc := rawConn(t, s.g)
	firstSnapshot(t, msgs)
	want := s.tell(t, terminate)
	s.rt.set(func(r *realtimeFake) { r.pendErr = errors.New("database down") })
	s.free()
	eventually(t, func() bool { return s.reads() > 2 }, "another read after the first one that failed")
	s.rt.set(func(r *realtimeFake) { r.pendErr = nil })
	wantAll(t, msgs, errc, want)
}

// While the reads fail, overflows do not add up to more and more reads: one is due at a time,
// resendRetry debounces after the last one that failed.
func TestFailedReadsDoNotMultiply(t *testing.T) {
	s := newOverflowStand(t)
	msgs, _ := rawConn(t, s.g)
	firstSnapshot(t, msgs)
	s.rt.set(func(r *realtimeFake) { r.pendErr = errors.New("database down") })
	s.free()
	for range 20 {
		for _, ss := range s.hub.byPool() {
			ss[0].miss()
		}
		time.Sleep(5 * time.Millisecond)
	}
	before := s.reads()
	const gap = resendRetry * 20 * time.Millisecond
	time.Sleep(3 * gap)
	if n := s.reads() - before; n < 1 || n > 4 {
		t.Fatalf("%d reads in %v, want one in %v", n, 3*gap, gap)
	}
}
