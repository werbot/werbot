package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// stallOpenInfo makes every ticket read wait until hold is closed or its
// context ends; started counts the reads, ended gets the result of each.
func stallOpenInfo(rt *realtimeFake) (hold chan struct{}, started *atomic.Int32, ended chan error) {
	hold, started, ended = make(chan struct{}), new(atomic.Int32), make(chan error, 8)
	rt.set(func(r *realtimeFake) {
		r.openInfo = func(ctx context.Context, _, _, _ uuid.UUID) (string, netip.Addr, error) {
			started.Add(1)
			var err error
			select {
			case <-hold:
			case <-ctx.Done():
				err = ctx.Err()
			}
			ended <- err
			return "web", netip.Addr{}, err
		}
	})
	return hold, started, ended
}

// wantDropLogged waits for the drop warning; it names the instance, not the ticket.
func wantDropLogged(t *testing.T, logs *syncBuffer, g *gw, ticket uuid.UUID) {
	t.Helper()
	eventually(t, func() bool { return strings.Contains(string(logs.bytes()), "stream open dropped") }, "the drop warning")
	if out := string(logs.bytes()); !strings.Contains(out, g.InstanceID.String()) || strings.Contains(out, ticket.String()) {
		t.Fatalf("want a drop warning with the instance and without the ticket id:\n%s", out)
	}
}

// A terminate queued behind opens whose ticket reads stall goes out at once;
// the opens follow once their tickets are read.
func TestHubTerminateNotDelayedByOpenStream(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	msgs, errc := rawConn(t, g)
	firstSnapshot(t, msgs)
	hold, _, _ := stallOpenInfo(rt)

	opens := map[string]bool{}
	for range 3 {
		ticket := uuid.NewString()
		opens[ticket] = true
		b.hub.StreamOpen(g.InstanceID.String() + ":" + ticket)
	}
	session := uuid.New()
	b.hub.SessionTerminate(g.InstanceID.String() + ":" + session.String())
	if m := nextControl(t, msgs, errc, time.Second); m.GetTerminate().GetSessionId() != session.String() {
		t.Fatalf("got %v, want the terminate while the ticket reads stall", m)
	}
	close(hold)
	for range 3 {
		id := nextControl(t, msgs, errc, time.Second).GetOpenStream().GetTicketId()
		if !opens[id] {
			t.Fatalf("got ticket %q, want one of %v", id, opens)
		}
		delete(opens, id)
	}
}

// An open whose ticket was read while the control queue is full is dropped
// with a warning; the queued messages and the stream survive.
func TestHubOpenStreamReadyQueueFull(t *testing.T) {
	var logs syncBuffer
	b, rt := newRealtimeBench(t, &logs)
	g := b.instance(t, b.org, uuid.New())
	holdApproval := make(chan struct{})
	b.f.approvals.with(func(a *fakeApprovals) { a.hold = holdApproval })
	msgs, errc := rawConn(t, g)
	firstSnapshot(t, msgs)
	holdRead, started, _ := stallOpenInfo(rt)

	ticket := uuid.New()
	b.hub.StreamOpen(g.InstanceID.String() + ":" + ticket.String())
	eventually(t, func() bool { return started.Load() == 1 }, "the ticket read")
	b.hub.ApprovalDecided(g.InstanceID.String() + ":" + uuid.NewString()) // the send loop waits in Get
	eventually(t, func() (ok bool) {
		b.f.approvals.with(func(a *fakeApprovals) { ok = len(a.gets) == 1 })
		return ok
	}, "the stream waiting for an approval")
	for range ControlQueueSize {
		b.hub.SessionTerminate(g.InstanceID.String() + ":" + uuid.NewString())
	}
	close(holdRead)
	wantDropLogged(t, &logs, g, ticket)
	close(holdApproval)
	for i := range ControlQueueSize {
		if m := nextControl(t, msgs, errc, time.Second); m.GetTerminate() == nil {
			t.Fatalf("message %d: got %v, want a terminate", i, m)
		}
	}
	if extra := nextControl(t, msgs, errc, 200*time.Millisecond); extra != nil {
		t.Fatalf("got %v beyond the queue", extra)
	}
}

// The end of the Connect stream ends its running ticket reads, well before
// streamOpenTimeout.
func TestHubOpenStreamReadEndsWithStream(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	msgs, _ := rawConn(t, g)
	firstSnapshot(t, msgs)
	_, started, ended := stallOpenInfo(rt)
	b.hub.StreamOpen(g.InstanceID.String() + ":" + uuid.NewString())
	eventually(t, func() bool { return started.Load() == 1 }, "the ticket read")

	b.hub.Shutdown()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the read ended with %v, want canceled", err)
		}
	case <-time.After(streamOpenTimeout / 2):
		t.Fatal("the ticket read outlives its stream")
	}
}

// Two streams of one instance, as during a reconnect, get an open once each.
func TestHubOpenStreamOncePerStream(t *testing.T) {
	b, _ := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	msgs1, err1 := rawConn(t, g)
	firstSnapshot(t, msgs1)
	msgs2, err2 := rawConn(t, g)
	firstSnapshot(t, msgs2)

	ticket := uuid.NewString()
	b.hub.StreamOpen(g.InstanceID.String() + ":" + ticket)
	if m := nextControl(t, msgs1, err1, time.Second); m.GetOpenStream().GetTicketId() != ticket {
		t.Fatalf("first stream got %v", m)
	}
	if m := nextControl(t, msgs2, err2, time.Second); m.GetOpenStream().GetTicketId() != ticket {
		t.Fatalf("second stream got %v", m)
	}
	if extra := nextControl(t, msgs1, err1, 200*time.Millisecond); extra != nil {
		t.Fatalf("first stream got %v again", extra)
	}
	if extra := nextControl(t, msgs2, err2, 200*time.Millisecond); extra != nil {
		t.Fatalf("second stream got %v again", extra)
	}
}
