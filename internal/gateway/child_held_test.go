package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A held server ends a child with its parent. The one who runs the command tells its
// client why: the pipeline would do it on the stderr of the command, once more and
// sometimes too late, as the end of the parent does not wait for it. A terminal reads it
// on its screen, as after every other end that is told.
func TestHeldEndsChild(t *testing.T) {
	for _, kind := range []Kind{KindExec, KindTerminal} {
		t.Run(string(kind), func(t *testing.T) {
			for range 20 { // who comes first, the child or its parent, is chance
				e := newChildEnv(t)
				var out, errOut syncBuffer
				ctx, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: kind, Command: "id", Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut})
				require.NoError(t, err)
				require.True(t, e.inHeartbeat(s.ID), "positive control: it runs")
				e.f.with(func(f *fakeControl) { f.connected, f.held, f.downSince = false, true, time.Now().Add(-2*StaleAfter) })
				e.p.checkStale(time.Now())
				endsWithin(ctx, t)
				require.ErrorIs(t, context.Cause(ctx), ErrStaleHeld)
				end(nil)
				<-e.done
				requireEnds(t, e.f, s.ID, "policy_stale")
				requireEnds(t, e.f, e.parent.ID, "policy_stale")
				assert.Empty(t, errOut.String())
				want := ""
				if kind == KindTerminal {
					want = cutLine
				}
				assert.Equal(t, want, out.String())
			}
		})
	}
}
