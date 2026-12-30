package tunnel

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Every heartbeat asks again to end the sessions that Settle returns.
func TestHeartbeatAsksAgain(t *testing.T) {
	b, _ := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	s1, s2 := uuid.New(), uuid.New()
	b.f.with(func(f *fake) { f.asked = []uuid.UUID{s1, s2} })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st := g.client.Connect(ctx)
	for beat := range 3 {
		heartbeat(t, st)
		for _, want := range []uuid.UUID{s1, s2} {
			var got *gatewayv1.Terminate
			for got == nil {
				m, err := st.Receive()
				if err != nil {
					t.Fatalf("heartbeat %d: %v", beat, err)
				}
				got = m.GetTerminate()
			}
			if got.GetSessionId() != want.String() || got.GetReason() != "terminated" {
				t.Fatalf("heartbeat %d: got %v, want terminate %s", beat, got, want)
			}
		}
	}
}

// More sessions to end than the queue holds: the stream stays and sends all that are pending.
func TestHeartbeatAsksMoreThanQueue(t *testing.T) {
	s := newOverflowStand(t)
	want := map[string]bool{}
	var ids []uuid.UUID
	for range ControlQueueSize + 36 {
		ids = append(ids, uuid.New())
		want[ids[len(ids)-1].String()] = true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st := s.g.client.Connect(ctx)
	heartbeat(t, st)
	eventually(t, func() bool { return s.reads() == 1 }, "the first resend, which finds none")
	s.f.with(func(f *fake) { f.asked = ids })
	s.rt.set(func(r *realtimeFake) { r.pending = ids })
	heartbeat(t, st)
	eventually(t, func() bool {
		for _, ss := range s.hub.byPool() {
			return len(ss[0].ctl) == ControlQueueSize
		}
		return false
	}, "the queue filled by the heartbeat")
	s.free()
	for len(want) > 0 {
		m, err := st.Receive()
		if err != nil {
			t.Fatalf("%d messages never came: %v", len(want), err)
		}
		delete(want, m.GetTerminate().GetSessionId())
	}
}

// heartbeat sends an empty heartbeat on st.
func heartbeat(t *testing.T, st *connect.BidiStreamForClient[gatewayv1.ConnectRequest, gatewayv1.ConnectResponse]) {
	t.Helper()
	if err := st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{Version: "1.0"}}}); err != nil {
		t.Fatal(err)
	}
}
