package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/sdk"
)

// tailFilter is a digitFilter that fails on what it held.
type tailFilter struct{ digitFilter }

type tailStream struct{ io.WriteCloser }

func (f *tailFilter) Stream(dst io.Writer) io.WriteCloser {
	return tailStream{f.digitFilter.Stream(dst)}
}

func (tailStream) Close() error { return errors.New("cannot mask") }

// A child whose held output is lost while it ends says so to its caller: when end
// returned, its context has the reason. After any other end it has none.
func TestChildEndTellsLostOutput(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))     // the goroutine that tells the context comes late then
	long := strings.Repeat("x", 2*recorder.MaxChunkRaw) // no line: the filter holds it, and it is more than a chunk
	for name, c := range map[string]struct {
		filter     sdk.SessionFilter
		record     bool
		out, cause string
	}{
		"nothing is lost": {&digitFilter{}, true, long, ""},
		"filter":          {&tailFilter{}, true, "", EndReasonFilterFailed},
		"recording":       {&digitFilter{}, false, "", recorder.EndReasonRecordingUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			for range 5 {
				e := newChildEnv(t)
				spy := &filterSpy{}
				spy.set(func(context.Context) (sdk.SessionFilter, error) { return c.filter, nil })
				e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
				e.p.cfg.Runtime.AddOutputFilter(spy.filter())
				if !c.record {
					loseRecordings(e.p)
				}
				var out syncBuffer
				ctx, s, end := e.child(t, &out)
				_, err := io.WriteString(s.Exec.Stdout, long)
				require.NoError(t, err)
				s.Exec.SetExitStatus(0)
				require.NoError(t, ctx.Err())
				end(nil)
				assert.True(t, out.String() == c.out)
				if c.cause == "" {
					require.NoError(t, ctx.Err())
					requireEnds(t, e.f, s.ID, "closed")
					continue
				}
				require.EqualError(t, context.Cause(ctx), c.cause)
				requireEnds(t, e.f, s.ID, c.cause)
			}
		})
	}
}
