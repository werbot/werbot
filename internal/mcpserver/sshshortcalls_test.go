package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A kept connection that was lost is replaced also when every call ends before
// the limit to open a session: first one that ends by its deadline or by its
// cancel, then another that ends within the limit too. Each command runs at most once.
func TestExecShortCallsReplaceLostConnection(t *testing.T) {
	ends := map[string]func(t *testing.T) (context.Context, context.CancelFunc){
		"deadline": func(t *testing.T) (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 100*time.Millisecond)
		},
		"cancel": func(t *testing.T) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel)
			return ctx, cancel
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			r := newConnRig(t, echo)
			r.b.conns.openLimit = 2 * time.Second
			r.runs(t, "one")
			r.runs(t, "kept") // a call on the kept connection goes well
			require.Len(t, r.d.list(), 1)
			r.d.list()[0].mute.Store(true)

			ctx, cancel := end(t)
			defer cancel()
			_, err := r.exec(ctx, "srv", "lost")
			require.Error(t, err, "the first short call ends on the lost connection")

			ctx, cancel = context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, err := r.output(ctx, "srv", "two")
			require.NoError(t, err, "the second short call gets a new connection")
			assert.Equal(t, "two", out)
			assert.Len(t, r.d.list(), 2)
			_, _, commands := r.g.seen()
			assert.Equal(t, []string{"one", "kept", "two"}, commands, "no command ran twice")
		})
	}
}
