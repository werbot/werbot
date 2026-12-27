package tunnel

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// stuckEnd is Sessions whose End waits until its context ends.
type stuckEnd struct{ *fake }

func (stuckEnd) End(ctx context.Context, _, _, _ uuid.UUID, _ string, _ *Counters, _ *SessionResult) error {
	<-ctx.Done()
	return ctx.Err()
}

// leavingIngest is Recordings whose caller goes while Begin succeeds.
type leavingIngest struct {
	*fakeIngest
	leave context.CancelFunc
}

func (r leavingIngest) Begin(context.Context, uuid.UUID, uuid.UUID) error {
	r.leave()
	return nil
}

// A caller that went while its recording began gets no session, so it ends.
func TestTunnelStartEndsWithoutItsCaller(t *testing.T) {
	f := newFake()
	f.owned = true
	h, gctx, _ := handlerFor(f.deps())
	gctx, leave := context.WithCancel(gctx)
	h.d.Recordings = leavingIngest{&f.ingest, leave}
	_, err := h.StartSession(gctx, connect.NewRequest(dbStart("orders")))
	wantCode(t, err, connect.CodeUnavailable, "recording unavailable")
	if len(f.ends) != 1 || f.ends[0].id != f.sessionID || f.ends[0].reason != "error" {
		t.Fatalf("ends %+v, want session %v once with error", f.ends, f.sessionID)
	}
}

// The end of a session whose caller went is tried without the caller, and for
// seconds only: a stopping server waits for the database connection it uses.
func TestTunnelUnrecordedEndIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.owned = true
		d := f.deps()
		d.Sessions = stuckEnd{f}
		h, gctx, _ := handlerFor(d)
		gctx, leave := context.WithCancel(gctx)
		h.d.Recordings = leavingIngest{&f.ingest, leave}
		start := time.Now()
		_, err := h.StartSession(gctx, connect.NewRequest(dbStart("app")))
		wantCode(t, err, connect.CodeUnavailable, "recording unavailable")
		if took := time.Since(start); took != 3*time.Second {
			t.Fatalf("the end took %v, want 3s: tried without its caller, and given up", took)
		}
	})
}
