package gateway

import (
	"context"
	"io"
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// lateContext is a context that has ended before its Done and the functions of
// context.AfterFunc tell: they come on goroutines of their own, here never.
type lateContext struct{ context.Context }

func (lateContext) Done() <-chan struct{} { return nil }

// The end of a session breaks the connections of a child and tells its context on two
// goroutines. A caller whose connection breaks first, or that gets none, finds the reason
// all the same; when only the target broke it, there is none.
func TestChildKnowsWhyItsConnectionBroke(t *testing.T) {
	for name, c := range map[string]struct {
		connected bool // when the session ends
		cause     error
	}{
		"it runs, revoked":      {true, causeRevoked},
		"it runs, idle":         {true, causeIdle},
		"it starts, revoked":    {false, causeRevoked},
		"it starts, over limit": {false, causeMax},
		"the target broke it":   {true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			session, end := context.WithCancelCause(t.Context())
			defer end(nil)
			near, far := net.Pipe()
			defer far.Close()
			s := &Session{Exec: &Exec{Stdout: io.Discard, Stderr: io.Discard}, Recording: NopRecording(uuid.Nil, 0, 0, "")}
			s.Dial = dialWithin(session, func(context.Context, string, string) (net.Conn, error) { return near, nil })
			child := &childConn{touch: func() {}, opened: make(chan childOpened, 1), ended: make(chan error, 1)}
			served := make(chan error, 1)
			go func() { served <- child.Serve(lateContext{session}, s) }()
			o := <-child.opened
			require.NoError(t, o.ctx.Err())

			broken := func() {
				if c.cause == nil {
					_ = far.Close()
					return
				}
				end(c.cause)
			}
			if !c.connected {
				broken()
			}
			conn, err := o.s.Dial(t.Context(), "tcp", "10.0.0.5:6443")
			if c.connected {
				require.NoError(t, err)
				broken()
				_, err = conn.Read(make([]byte, 1)) // returns once the connection is broken
			}
			require.Error(t, err)
			require.Equal(t, c.cause, context.Cause(o.ctx))
			child.ended <- nil
			require.NoError(t, <-served)
		})
	}
}
