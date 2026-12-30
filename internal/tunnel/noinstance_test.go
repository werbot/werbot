package tunnel

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const noInstanceText = "gateway instance does not exist"

// TestNoInstanceAnswer: only a database that was read and has no such instance gives the
// exact answer, on a new call, a new stream and an open one. Another certificate and a
// database that fails do not.
func TestNoInstanceAnswer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		code  connect.Code
		exact bool
	}{
		{"no such instance", ErrNoInstance, connect.CodeUnauthenticated, true},
		{"another certificate", apperr.ErrUnauthenticated, connect.CodeUnauthenticated, false},
		{"database down", errors.New("connection refused"), connect.CodeUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBench(t, func(h *Hub) { h.debounce = 10 * time.Millisecond })
			g := b.instance(t, b.org, uuid.New())
			open := g.connect(t, nil)
			open.next(t, 2*time.Second)
			b.f.with(func(f *fake) { f.authErr[g.InstanceID] = tc.err })
			b.hub.OrgChanged(b.org.String())
			for how, err := range map[string]error{"open stream": open.closed(t, 2*time.Second),
				"new stream": g.connect(t, nil).closed(t, 2*time.Second), "call": g.call(t)} {
				wantCode(t, err, tc.code, "")
				var ce *connect.Error
				exact := errors.As(err, &ce) && ce.Message() == noInstanceText && connect.IsWireError(err)
				if exact != tc.exact {
					t.Errorf("%s: %v, exact answer %v, want %v", how, err, exact, tc.exact)
				}
			}
		})
	}
}
